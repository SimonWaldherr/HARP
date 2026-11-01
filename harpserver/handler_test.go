package harpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

type contextProxyClient struct {
	stubProxyClient
	ctx context.Context
}

func (s *contextProxyClient) Context() context.Context { return s.ctx }

func TestHandlersCancelWithStream(t *testing.T) {
	for _, kind := range []string{"handler", "helper"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream := &contextProxyClient{ctx: ctx}
			started, finished := make(chan struct{}), make(chan struct{})
			stop := make(chan struct{})
			cancelled := make(chan error, 1)
			handle := func(req *http.Request) {
				close(started)
				select {
				case <-req.Context().Done():
					cancelled <- req.Context().Err()
				case <-stop:
				}
			}
			req := &pb.HTTPRequest{Method: "GET", Url: "/api", Timestamp: time.Now().UnixNano()}
			go func() {
				defer close(finished)
				if kind == "handler" {
					server := &BackendServer{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { handle(r) })}
					server.handleRequest(stream, req, nil, &sync.Mutex{}, nil, nil)
				} else {
					helper := &RemoteHelper{}
					helper.handleRequest(stream, req, map[string]HelperRoute{"/api": {Handler: func(r *http.Request) (int, map[string]string, string) {
						handle(r)
						return http.StatusOK, nil, ""
					}}}, &sync.Mutex{})
				}
			}()
			defer func() {
				close(stop)
				select {
				case <-finished:
				case <-time.After(time.Second):
					t.Error("handler did not stop")
				}
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("handler did not start")
			}
			cancel()
			select {
			case err := <-cancelled:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("unexpected cancellation: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("stream cancellation did not reach handler")
			}
		})
	}
}

func TestResponseRecorder(t *testing.T) {
	rr := newResponseRecorder()

	if rr.code != http.StatusOK {
		t.Errorf("expected default status 200, got %d", rr.code)
	}

	rr.Header().Set("Content-Type", "text/plain")
	if rr.Header().Get("Content-Type") != "text/plain" {
		t.Error("expected Content-Type header to be set")
	}

	rr.WriteHeader(http.StatusCreated)
	if rr.code != http.StatusCreated {
		t.Errorf("expected status 201, got %d", rr.code)
	}

	n, err := rr.Write([]byte("hello world"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 11 {
		t.Errorf("expected 11 bytes written, got %d", n)
	}
	if rr.Body.String() != "hello world" {
		t.Errorf("expected body 'hello world', got %q", rr.Body.String())
	}
}

func TestStreamingResponseWriterFlushesChunks(t *testing.T) {
	type sentChunk struct {
		status  int
		headers http.Header
		body    string
		end     bool
	}
	var chunks []sentChunk
	writer := newStreamingResponseWriter(func(statusCode int, headers http.Header, trailers http.Header, body []byte, end bool) error {
		chunks = append(chunks, sentChunk{status: statusCode, headers: headers, body: string(body), end: end})
		return nil
	})

	writer.Header().Set("Content-Type", "text/event-stream")
	writer.WriteHeader(http.StatusAccepted)
	if _, err := writer.Write([]byte("data: one\n\n")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	writer.Flush()
	if _, err := writer.Write([]byte("data: two\n\n")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	if len(chunks) != 3 {
		t.Fatalf("expected 3 chunks, got %d", len(chunks))
	}
	if chunks[0].status != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d", http.StatusAccepted, chunks[0].status)
	}
	if chunks[0].headers.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("expected first chunk headers to include content type")
	}
	if chunks[1].headers != nil {
		t.Fatalf("expected second chunk to omit repeated headers")
	}
	if !chunks[2].end {
		t.Fatal("expected final chunk to be marked as end")
	}
}

type captureStreamingClient struct {
	stubProxyClient
	responses []*pb.HTTPResponse
}

func (s *captureStreamingClient) Send(msg *pb.ClientMessage) error {
	s.responses = append(s.responses, msg.GetHttpResponse())
	return nil
}

func TestStreamingResponseOwnsBody(t *testing.T) {
	for _, payload := range [][]byte{[]byte("Grüße"), {0, 255, 128}} {
		t.Run(fmt.Sprintf("%x", payload), func(t *testing.T) {
			body := bytes.Clone(payload)
			stream := &captureStreamingClient{}
			route := RouteConfig{Streaming: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(body)
				clear(body)
			})}
			(&BackendServer{}).handleStreamingRequest(stream, &pb.HTTPRequest{RequestId: "test"}, httptest.NewRequest(http.MethodGet, "/", nil), route, &sync.Mutex{})
			if len(stream.responses) != 2 || !bytes.Equal(stream.responses[0].BodyBytes, payload) || stream.responses[0].Body != pb.BodyStringForLegacy(payload) {
				t.Fatalf("streamed response changed: %v", stream.responses)
			}
		})
	}
}

func TestResponseRecorderMultipleWrites(t *testing.T) {
	rr := newResponseRecorder()
	rr.Write([]byte("foo"))
	rr.Write([]byte("bar"))
	if rr.Body.String() != "foobar" {
		t.Errorf("expected 'foobar', got %q", rr.Body.String())
	}
}

func TestHeaderToMap(t *testing.T) {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("X-Custom", "value")

	m := headerToMap(h)

	if m["Content-Type"] != "application/json" {
		t.Errorf("expected 'application/json', got %q", m["Content-Type"])
	}
	if m["X-Custom"] != "value" {
		t.Errorf("expected 'value', got %q", m["X-Custom"])
	}
}

func TestHeaderToMapEmpty(t *testing.T) {
	m := headerToMap(http.Header{})
	if len(m) != 0 {
		t.Errorf("expected empty map, got %d entries", len(m))
	}
}

func TestConvertProtoToHTTPRequest(t *testing.T) {
	tests := []struct {
		name    string
		method  string
		url     string
		body    string
		headers map[string]string
	}{
		{
			name:    "simple GET",
			method:  "GET",
			url:     "http://example.com/test",
			body:    "",
			headers: map[string]string{"Accept": "text/html"},
		},
		{
			name:    "POST with body",
			method:  "POST",
			url:     "http://example.com/api",
			body:    `{"key":"value"}`,
			headers: map[string]string{"Content-Type": "application/json"},
		},
		{
			name:    "QUERY with body",
			method:  "QUERY",
			url:     "http://example.com/search",
			body:    `{"query":"test"}`,
			headers: map[string]string{"Content-Type": "application/json"},
		},
		{
			name:    "URL with query params",
			method:  "GET",
			url:     "http://example.com/search?q=test&page=1",
			body:    "",
			headers: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			protoReq := &pb.HTTPRequest{
				Method:  tc.method,
				Url:     tc.url,
				Body:    tc.body,
				Headers: tc.headers,
			}

			req, err := convertProtoToHTTPRequest(protoReq)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if req.Method != tc.method {
				t.Errorf("expected method %q, got %q", tc.method, req.Method)
			}
			if req.URL.String() != tc.url {
				t.Errorf("expected URL %q, got %q", tc.url, req.URL.String())
			}
			body, err := io.ReadAll(req.Body)
			if err != nil || string(body) != tc.body {
				t.Errorf("body = %q, error = %v; want %q", body, err, tc.body)
			}
			for k, v := range tc.headers {
				if req.Header.Get(k) != v {
					t.Errorf("expected header %s=%q, got %q", k, v, req.Header.Get(k))
				}
			}
		})
	}
}

func TestConvertProtoToHTTPRequestPrefersRepeatedHeadersAndBodyBytes(t *testing.T) {
	protoReq := &pb.HTTPRequest{
		Method: "POST",
		Url:    "http://example.com/api",
		Body:   "legacy",
		Headers: map[string]string{
			"Set-Cookie": "legacy=1",
		},
		HeaderValues: []*pb.HTTPHeader{{
			Name:   "Set-Cookie",
			Values: []string{"a=1", "b=2"},
		}},
		BodyBytes: []byte{0, 1, 2},
	}

	req, err := convertProtoToHTTPRequest(protoReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := req.Header.Values("Set-Cookie"); len(got) != 2 || got[0] != "a=1" || got[1] != "b=2" {
		t.Fatalf("expected repeated Set-Cookie headers, got %#v", got)
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("unexpected body read error: %v", err)
	}
	if !bytes.Equal(body, []byte{0, 1, 2}) {
		t.Fatalf("expected binary body, got %#v", body)
	}
}

func TestConvertProtoToHTTPRequestUsesForwardedHost(t *testing.T) {
	protoReq := &pb.HTTPRequest{
		Method: "GET",
		Url:    "/api",
		Headers: map[string]string{
			"Host":             "internal.example.test",
			"X-Forwarded-Host": "public.example.test, edge.example.test",
		},
	}

	req, err := convertProtoToHTTPRequest(protoReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Host != "public.example.test" {
		t.Fatalf("expected forwarded host, got %q", req.Host)
	}
}

func TestConvertProtoToHTTPRequestFallsBackToHostHeader(t *testing.T) {
	protoReq := &pb.HTTPRequest{
		Method:  "GET",
		Url:     "/api",
		Headers: map[string]string{"Host": "internal.example.test"},
	}

	req, err := convertProtoToHTTPRequest(protoReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.Host != "internal.example.test" {
		t.Fatalf("expected host header fallback, got %q", req.Host)
	}
}

func TestConvertProtoToHTTPRequestInvalidURL(t *testing.T) {
	protoReq := &pb.HTTPRequest{
		Method: "GET",
		Url:    "://invalid",
	}

	_, err := convertProtoToHTTPRequest(protoReq)
	if err == nil {
		t.Error("expected error for invalid URL")
	}
}

func TestBackendServerFields(t *testing.T) {
	srv := &BackendServer{
		Name:     "test-backend",
		Domain:   ".*",
		Route:    "/api",
		Key:      "secret",
		ProxyURL: "localhost:50054",
	}

	if srv.Name != "test-backend" {
		t.Errorf("unexpected Name: %s", srv.Name)
	}
	if srv.Domain != ".*" {
		t.Errorf("unexpected Domain: %s", srv.Domain)
	}
}
