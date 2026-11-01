package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func TestSlowStreamingDeliveryDoesNotBlockOtherResponses(t *testing.T) {
	pending := &pendingHTTPResponse{ch: make(chan *pb.HTTPResponse, 1), done: make(chan struct{}), overflow: make(chan struct{})}
	pending.ch <- &pb.HTTPResponse{}
	resp := &pb.HTTPResponse{Headers: map[string]string{pb.StreamHeader: "1"}}
	for i := 0; i < responseBurstBufferSize+2; i++ {
		if !deliverPendingResponse(context.Background(), resp, pending) {
			break
		}
	}
	select {
	case <-pending.overflow:
	default:
		t.Fatal("overflow did not abort the slow response")
	}
	other := &pendingHTTPResponse{ch: make(chan *pb.HTTPResponse, 1), done: make(chan struct{}), overflow: make(chan struct{})}
	if !deliverPendingResponse(context.Background(), resp, other) || <-other.ch != resp {
		t.Fatal("slow stream blocked another response")
	}
}

func TestStreamingBurstIsBufferedInOrder(t *testing.T) {
	pending := &pendingHTTPResponse{ch: make(chan *pb.HTTPResponse, 1), done: make(chan struct{}), overflow: make(chan struct{})}
	defer close(pending.done)
	for i := 0; i < responseBurstBufferSize/2; i++ {
		resp := &pb.HTTPResponse{Status: int32(i), Headers: map[string]string{pb.StreamHeader: "1"}}
		if !deliverPendingResponse(context.Background(), resp, pending) {
			t.Fatalf("burst chunk %d was rejected", i)
		}
	}
	for i := 0; i < responseBurstBufferSize/2; i++ {
		select {
		case resp := <-pending.ch:
			if resp.Status != int32(i) {
				t.Fatalf("chunk %d has sequence %d", i, resp.Status)
			}
		case <-time.After(time.Second):
			t.Fatal("burst did not drain")
		}
	}
}

func TestStreamingBurstHasByteLimit(t *testing.T) {
	pending := &pendingHTTPResponse{ch: make(chan *pb.HTTPResponse, 1), done: make(chan struct{}), overflow: make(chan struct{})}
	defer close(pending.done)
	pending.ch <- &pb.HTTPResponse{}
	chunk := &pb.HTTPResponse{BodyBytes: make([]byte, 3<<20), Headers: map[string]string{pb.StreamHeader: "1"}}
	if !deliverPendingResponse(context.Background(), chunk, pending) || !deliverPendingResponse(context.Background(), chunk, pending) {
		t.Fatal("burst rejected before byte limit")
	}
	if deliverPendingResponse(context.Background(), chunk, pending) {
		t.Fatal("burst exceeded byte limit")
	}
}

func TestSlowWebSocketDoesNotBlockOtherResponses(t *testing.T) {
	tunnel := &proxyWebSocketTunnel{ch: make(chan *pb.WebSocketData, 1), done: make(chan struct{}), overflow: make(chan struct{})}
	tunnel.ch <- &pb.WebSocketData{}
	if deliverPendingWebSocket(context.Background(), &pb.WebSocketData{}, tunnel) {
		t.Fatal("full WebSocket buffer should fail")
	}
	select {
	case <-tunnel.overflow:
	default:
		t.Fatal("overflow did not close the slow tunnel")
	}
	other := &pendingHTTPResponse{ch: make(chan *pb.HTTPResponse, 1), done: make(chan struct{}), overflow: make(chan struct{})}
	if !deliverPendingResponse(context.Background(), &pb.HTTPResponse{}, other) {
		t.Fatal("slow WebSocket blocked another response")
	}
}

type failingStreamWriter struct{ *httptest.ResponseRecorder }

func (w *failingStreamWriter) Write([]byte) (int, error) { return 0, errors.New("client disconnected") }

func TestStreamingWriteFailureReleasesRequest(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	config.EnableCache = false
	config.RequestTimeout = "1h"
	conn.stream = &cachePathBackendStream{response: &pb.HTTPResponse{
		Status: 200, Body: "chunk", Headers: map[string]string{pb.StreamHeader: "1"},
	}}
	done := make(chan struct{})
	go func() {
		httpHandler(&failingStreamWriter{httptest.NewRecorder()}, req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handler waited for another chunk after a client write failure")
	}
	if conn.inflight.Load() != 0 || metrics.ActiveStreams.Value() != 0 {
		t.Fatal("stream resources were not released")
	}
}

type blockedStreamWriter struct {
	*httptest.ResponseRecorder
	started chan struct{}
	release chan struct{}
}

func (w *blockedStreamWriter) Write(body []byte) (int, error) {
	close(w.started)
	<-w.release
	return w.ResponseRecorder.Write(body)
}

type burstBackendStream struct {
	pb.HarpService_ProxyServer
	writer   *blockedStreamWriter
	finished chan struct{}
}

func (s *burstBackendStream) Send(msg *pb.ServerMessage) error {
	requestID := msg.GetHttpRequest().RequestId
	pending, _ := pendingResponses.Get(requestID)
	chunk := &pb.HTTPResponse{RequestId: requestID, Status: 200, Body: "chunk", Headers: map[string]string{pb.StreamHeader: "1"}}
	deliverPendingResponse(context.Background(), chunk, pending)
	go func() {
		<-s.writer.started
		for i := 0; i <= responseChannelBufferSize+responseBurstBufferSize+1; i++ {
			deliverPendingResponse(context.Background(), chunk, pending)
		}
		close(s.finished)
	}()
	return nil
}

func TestSlowStreamAbortsIncompleteResponse(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	config.EnableCache = false
	w := &blockedStreamWriter{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}), release: make(chan struct{})}
	stream := &burstBackendStream{writer: w, finished: make(chan struct{})}
	conn.stream = stream
	finished := make(chan any, 1)
	go func() {
		defer func() { finished <- recover() }()
		httpHandler(w, req)
	}()
	select {
	case <-stream.finished:
	case <-time.After(time.Second):
		close(w.release)
		t.Fatal("backend receiver blocked on the slow client")
	}
	close(w.release)
	select {
	case result := <-finished:
		if result != http.ErrAbortHandler {
			t.Fatalf("incomplete response ended without transport abort: %v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("slow response did not terminate")
	}
}

type overflowNetworkStream struct {
	pb.HarpService_ProxyServer
	release  chan struct{}
	finished chan struct{}
}

func (s *overflowNetworkStream) Send(msg *pb.ServerMessage) error {
	id := msg.GetHttpRequest().RequestId
	pending, _ := pendingResponses.Get(id)
	chunk := &pb.HTTPResponse{RequestId: id, Status: 200, Body: "first", Headers: map[string]string{pb.StreamHeader: "1"}}
	deliverPendingResponse(context.Background(), chunk, pending)
	go func() {
		<-s.release
		// Large enough to fill the proxy buffer even if the client drains a few chunks.
		for i := 0; i < 10000; i++ {
			if !deliverPendingResponse(context.Background(), chunk, pending) {
				break
			}
		}
		close(s.finished)
	}()
	return nil
}

func TestSlowStreamOverflowClosesHTTPResponse(t *testing.T) {
	_, backend := setupCachedRequest(t, http.MethodGet)
	config.EnableCache = false
	stream := &overflowNetworkStream{release: make(chan struct{}), finished: make(chan struct{})}
	backend.stream = stream
	server := httptest.NewServer(http.HandlerFunc(httpHandler))
	defer server.Close()
	req, err := http.NewRequest(http.MethodGet, server.URL+"/cached", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	req.SetBasicAuth("user", "secret")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "first" {
		t.Fatalf("initial response = %q, error %v", first, err)
	}
	close(stream.release)
	select {
	case <-stream.finished:
	case <-time.After(3 * time.Second):
		t.Fatal("backend receiver blocked on slow HTTP client")
	}
	_, err = io.ReadAll(resp.Body)
	if err == nil {
		t.Fatal("truncated streamed response appeared complete")
	}
}
