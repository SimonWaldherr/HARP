package main

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

type framingCaptureStream struct {
	pb.HarpService_ProxyServer
	mu       sync.Mutex
	requests []*pb.HTTPRequest
}

func TestHTTP2RejectsContentLengthMismatch(t *testing.T) {
	_, backend := setupCachedRequest(t, http.MethodPost)
	config.EnableCache = false
	stream := &framingCaptureStream{}
	backend.stream = stream
	var handlerMu sync.Mutex
	var handlers sync.WaitGroup
	stopping := false
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerMu.Lock()
		if stopping {
			handlerMu.Unlock()
			return
		}
		handlers.Add(1)
		handlerMu.Unlock()
		defer handlers.Done()
		httpHandler(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer func() {
		handlerMu.Lock()
		stopping = true
		handlerMu.Unlock()
		server.Close()
		handlers.Wait()
	}()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	conn, err := tls.Dial("tcp", server.Listener.Addr().String(), &tls.Config{RootCAs: roots, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, http2.ClientPreface); err != nil {
		t.Fatal(err)
	}
	framer := http2.NewFramer(conn, conn)
	if err := framer.WriteSettings(); err != nil {
		t.Fatal(err)
	}
	var block bytes.Buffer
	enc := hpack.NewEncoder(&block)
	for _, field := range []hpack.HeaderField{
		{Name: ":method", Value: "POST"}, {Name: ":scheme", Value: "https"},
		{Name: ":authority", Value: "example.com"}, {Name: ":path", Value: "/cached"},
		{Name: "authorization", Value: "Basic dXNlcjpzZWNyZXQ="}, {Name: "content-length", Value: "1"},
	} {
		if err := enc.WriteField(field); err != nil {
			t.Fatal(err)
		}
	}
	if err := framer.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block.Bytes(), EndHeaders: true}); err != nil {
		t.Fatal(err)
	}
	if err := framer.WriteData(1, true, []byte("DATA")); err != nil {
		t.Fatal(err)
	}
	for {
		frame, err := framer.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		switch f := frame.(type) {
		case *http2.RSTStreamFrame:
			if f.StreamID == 1 && len(stream.snapshot()) == 0 {
				return
			}
			t.Fatalf("unexpected reset or backend forwarding: %v", f)
		case *http2.HeadersFrame:
			if f.StreamID == 1 {
				if len(stream.snapshot()) != 0 {
					t.Fatal("malformed HTTP/2 body reached backend")
				}
				fields, err := hpack.NewDecoder(4096, nil).DecodeFull(f.HeaderBlockFragment())
				if err != nil {
					t.Fatal(err)
				}
				for _, field := range fields {
					if field.Name == ":status" && field.Value == "400" {
						return
					}
				}
				t.Fatalf("malformed HTTP/2 body returned unexpected headers: %v", fields)
			}
		}
	}
}

func (s *framingCaptureStream) Send(msg *pb.ServerMessage) error {
	req := msg.GetHttpRequest()
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	pending, ok := pendingResponses.Get(req.RequestId)
	if !ok {
		return fmt.Errorf("response channel not found")
	}
	pending.ch <- &pb.HTTPResponse{Status: http.StatusOK, Body: "ok"}
	return nil
}
func (s *framingCaptureStream) snapshot() []*pb.HTTPRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*pb.HTTPRequest(nil), s.requests...)
}

// The real server parser is part of the boundary: the handler cannot inspect
// framing fields already consumed or normalized by net/http.
func TestHTTP1RequestFramingPipeline(t *testing.T) {
	for _, tc := range []struct {
		name, request string
		wantStatus    int
		wantBodies    []string
	}{
		{"chunked and length", "POST /cached HTTP/1.1\r\nHost: example.com\r\nAuthorization: Basic dXNlcjpzZWNyZXQ=\r\nContent-Length: 1\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nDATA\r\n0\r\n\r\n", 200, []string{"DATA", ""}},
		{"conflicting lengths", "POST /cached HTTP/1.1\r\nHost: example.com\r\nContent-Length: 1\r\nContent-Length: 4\r\n\r\nDATA", 400, nil},
		{"invalid transfer encoding", "POST /cached HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: gzip, chunked\r\n\r\n0\r\n\r\n", 501, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, backend := setupCachedRequest(t, http.MethodPost)
			config.EnableCache = false
			stream := &framingCaptureStream{}
			backend.stream = stream
			server := httptest.NewServer(http.HandlerFunc(httpHandler))
			defer server.Close()
			conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(3 * time.Second))
			next := "GET /cached HTTP/1.1\r\nHost: example.com\r\nAuthorization: Basic dXNlcjpzZWNyZXQ=\r\nConnection: close\r\n\r\n"
			if _, err := io.WriteString(conn, tc.request+next); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, nil)
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if len(tc.wantBodies) > 1 {
				resp, err = http.ReadResponse(reader, nil)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Fatalf("pipelined response status = %d", resp.StatusCode)
				}
			}
			got := stream.snapshot()
			if len(got) != len(tc.wantBodies) {
				t.Fatalf("backend received %d requests, want %d", len(got), len(tc.wantBodies))
			}
			for i, body := range tc.wantBodies {
				if string(got[i].BodyBytes) != body {
					t.Fatalf("request %d body = %q, want %q", i, got[i].BodyBytes, body)
				}
				h := pb.HTTPHeaderFromProto(got[i].Headers, got[i].HeaderValues)
				if h.Get("Transfer-Encoding") != "" || (i == 0 && strings.TrimSpace(h.Get("Content-Length")) == "1") {
					t.Fatalf("ambiguous framing forwarded: %v", h)
				}
			}
		})
	}
}
