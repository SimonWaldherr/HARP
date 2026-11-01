package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"github.com/quic-go/quic-go/http3"
)

// Drops every fourth server datagram only after the QUIC handshake, leaving
// retransmission to the real transport rather than simulating HTTP failures.
type lossyPacketConn struct {
	net.PacketConn
	enabled atomic.Bool
	count   atomic.Uint64
	dropped atomic.Uint64
}

func (c *lossyPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.enabled.Load() && c.count.Add(1)%4 == 0 {
		c.dropped.Add(1)
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, addr)
}

func http3FaultServer(t *testing.T, handler http.Handler, lossy bool) (*http.Client, string, *lossyPacketConn) {
	t.Helper()
	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	cert := certServer.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(certServer.Certificate())
	certServer.Close()
	socket, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	packet := &lossyPacketConn{PacketConn: socket}
	var serverConn net.PacketConn = socket
	if lossy {
		serverConn = packet
	}
	server := &http3.Server{Handler: handler, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(serverConn) }()
	transport := &http3.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	t.Cleanup(func() { transport.Close(); server.Close(); socket.Close(); <-serverDone })
	return &http.Client{Transport: transport, Timeout: 15 * time.Second}, "https://" + socket.LocalAddr().String() + "/cached", packet
}
func faultRequest(t *testing.T, ctx context.Context, url string, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, methodQuery, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	req.SetBasicAuth("user", "secret")
	return req
}

type http3HeldBackend struct {
	pb.HarpService_ProxyServer
	first chan string
}

func (s *http3HeldBackend) Send(msg *pb.ServerMessage) error {
	req := msg.GetHttpRequest()
	if strings.Contains(req.Url, "id=first") {
		s.first <- req.RequestId
		return nil
	}
	pending, ok := pendingResponses.Get(req.RequestId)
	if !ok {
		return fmt.Errorf("request not pending")
	}
	pending.ch <- &pb.HTTPResponse{Status: 200, Body: "ok"}
	return nil
}
func TestHTTP3CancelReleasesRequestLimit(t *testing.T) {
	_, backend := setupCachedRequest(t, methodQuery)
	config.EnableCache = false
	requestSem = make(chan struct{}, 1)
	stream := &http3HeldBackend{first: make(chan string, 1)}
	backend.stream = stream
	done := make(chan string, 3)
	client, url, _ := http3FaultServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		httpHandler(w, r)
		done <- id
	}), false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstReq := faultRequest(t, ctx, url+"?id=first", nil)
	firstResult := make(chan error, 1)
	go func() {
		resp, err := client.Do(firstReq)
		if resp != nil {
			resp.Body.Close()
		}
		firstResult <- err
	}()
	var id string
	select {
	case id = <-stream.first:
	case <-time.After(10 * time.Second):
		t.Fatal("first request not forwarded")
	}
	resp, err := client.Do(faultRequest(t, context.Background(), url+"?id=second", nil))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("overload status = %d", resp.StatusCode)
	}
	cancel()
	select {
	case err = <-firstResult:
		if err == nil {
			t.Fatal("cancelled request succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("client cancellation did not complete")
	}
	completed := map[string]bool{}
	for len(completed) < 2 {
		select {
		case id := <-done:
			completed[id] = true
		case <-time.After(10 * time.Second):
			t.Fatal("server did not finish cancelled request")
		}
	}
	if !completed["first"] || !completed["second"] || len(requestSem) != 0 || backend.inflight.Load() != 0 || metrics.InflightRequests.Value() != 0 {
		t.Fatalf("resources retained after cancel: finished=%v slots=%d inflight=%d", completed, len(requestSem), backend.inflight.Load())
	}
	if _, ok := pendingResponses.Get(id); ok {
		t.Fatal("cancelled response still pending")
	}
	resp, err = client.Do(faultRequest(t, context.Background(), url+"?id=third", nil))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reused slot status = %d", resp.StatusCode)
	}
}

func TestHTTP3ConcurrentQueriesWithPacketLoss(t *testing.T) {
	_, backend := setupCachedRequest(t, methodQuery)
	config.EnableCache = false
	config.MaxRequestBodySize = 64 << 10
	rateLimiter = NewRateLimiter(10000)
	backend.stream = &http3LoadBackend{}
	client, url, packet := http3FaultServer(t, http.HandlerFunc(httpHandler), true)
	resp, err := client.Do(faultRequest(t, context.Background(), url, nil))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("warm-up status = %d", resp.StatusCode)
	}
	packet.enabled.Store(true)
	const requests = 24
	var wg sync.WaitGroup
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := bytes.Repeat([]byte(fmt.Sprintf("%03d", i)), 4096)
			req, err := http.NewRequest(methodQuery, url, bytes.NewReader(body))
			if err != nil {
				t.Error(err)
				return
			}
			req.Host = "example.com"
			req.SetBasicAuth("user", "secret")
			resp, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			got, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.ProtoMajor != 3 || resp.StatusCode != 200 || !bytes.Equal(got, body) {
				t.Errorf("query %d: status %d, body len %d, error %v", i, resp.StatusCode, len(got), err)
			}
		}(i)
	}
	wg.Wait()
	if packet.dropped.Load() == 0 {
		t.Fatal("test did not drop packets")
	}
	if backend.inflight.Load() != 0 || metrics.InflightRequests.Value() != 0 {
		t.Fatalf("inflight requests remain: %d", backend.inflight.Load())
	}
}
