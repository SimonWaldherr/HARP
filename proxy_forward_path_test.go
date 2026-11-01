package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func TestHopByHopHeaderNames(t *testing.T) {
	for _, name := range []string{
		"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"TE", "Trailer", "Transfer-Encoding", "Upgrade",
	} {
		for _, variant := range []string{name, strings.ToLower(name), strings.ToUpper(name)} {
			if !isHopByHopHeader(variant) {
				t.Errorf("hop-by-hop header %q was not recognized", variant)
			}
		}
	}
	for _, name := range []string{"", "Content-Type", "Set-Cookie", "X-Upgrade", "Connection-Extra", "TEst"} {
		if isHopByHopHeader(name) {
			t.Errorf("end-to-end header %q was classified as hop-by-hop", name)
		}
	}
}

func TestHTTPHandlerForwardedRequestBodies(t *testing.T) {
	for _, method := range []string{http.MethodGet, methodQuery, http.MethodPost} {
		for _, enabled := range []bool{false, true} {
			for _, payload := range [][]byte{nil, []byte("Grüße"), {0, 255, 128, 1}} {
				t.Run(fmt.Sprintf("%s/cache=%v/body=%x", method, enabled, payload), func(t *testing.T) {
					req, conn := setupCachedRequest(t, method)
					config.EnableCache = enabled
					cacheStore.Clear()
					body := newTrackedReadCloser(payload)
					req.Body, req.ContentLength = body, int64(len(payload))
					stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: 200, Body: "reply"}}
					conn.stream = stream
					rec := httptest.NewRecorder()
					httpHandler(rec, req)
					if rec.Code != http.StatusOK || stream.request == nil {
						t.Fatalf("request was not forwarded: status %d", rec.Code)
					}
					if !bytes.Equal(stream.request.BodyBytes, payload) || stream.request.Body != pb.BodyStringForLegacy(payload) {
						t.Fatalf("body representations changed: %q, %x", stream.request.Body, stream.request.BodyBytes)
					}
					if !body.closed {
						t.Fatal("request body was not closed")
					}
					if enabled && (method == http.MethodGet || method == methodQuery) {
						// Cache keys distinguish request bodies.
						conn.stream = nil
						req.Body = io.NopCloser(bytes.NewReader(payload))
						httpHandler(httptest.NewRecorder(), req)
						if metrics.CacheHits.Value() != 1 {
							t.Fatal("repeated request body did not hit the cache")
						}
						conn.stream = stream
						differentBody := append(bytes.Clone(payload), 'x')
						req.Body = io.NopCloser(bytes.NewReader(differentBody))
						req.ContentLength = int64(len(differentBody))
						httpHandler(httptest.NewRecorder(), req)
						if metrics.CacheMisses.Value() != 2 || !bytes.Equal(stream.request.BodyBytes, differentBody) {
							t.Fatal("different request body reused the cached response")
						}
					}
				})
			}
		}
	}
}

func TestQueryCacheSeparatesMetadataAndMethods(t *testing.T) {
	req, conn := setupCachedRequest(t, methodQuery)
	cacheStore.Clear()
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: 200, Body: "query result"}}
	conn.stream = stream
	send := func(method, contentType, control string) *httptest.ResponseRecorder {
		t.Helper()
		req.Method = method
		req.Header.Set("Content-Type", contentType)
		if control == "" {
			req.Header.Del("Cache-Control")
		} else {
			req.Header.Set("Cache-Control", control)
		}
		req.Body = io.NopCloser(strings.NewReader("same content"))
		req.ContentLength = int64(len("same content"))
		rec := httptest.NewRecorder()
		httpHandler(rec, req)
		return rec
	}
	if rec := send(methodQuery, "application/json", ""); rec.Code != 200 || stream.request.Method != methodQuery {
		t.Fatalf("QUERY forwarding failed: status %d", rec.Code)
	}
	if rec := send(methodQuery, "application/json", "only-if-cached"); rec.Code != 200 || rec.Body.String() != "query result" {
		t.Fatalf("QUERY cache hit failed: %d %q", rec.Code, rec.Body.String())
	}
	if rec := send(methodQuery, "application/sql", "only-if-cached"); rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("different content metadata hit cache: %d", rec.Code)
	}
	if rec := send(http.MethodGet, "application/json", "only-if-cached"); rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("GET reused QUERY entry: %d", rec.Code)
	}
	if rec := send(methodQuery, "application/sql", ""); rec.Code != 200 || metrics.CacheMisses.Value() != 4 || metrics.CacheHits.Value() != 1 {
		t.Fatalf("QUERY metadata miss failed: status %d, misses %d, hits %d", rec.Code, metrics.CacheMisses.Value(), metrics.CacheHits.Value())
	}
}

type failingQueryStream struct{ pb.HarpService_ProxyServer }

func (s *failingQueryStream) Send(*pb.ServerMessage) error { return fmt.Errorf("stream unavailable") }

func TestQueryRetriesOnAnotherBackend(t *testing.T) {
	req, first := setupCachedRequest(t, methodQuery)
	config.EnableCache = false
	config.LoadBalancingStrategy = loadBalancingFirst
	req.Body = io.NopCloser(strings.NewReader("query body"))
	req.ContentLength = int64(len("query body"))
	first.stream = &failingQueryStream{}
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: 200, Body: "result"}}
	second := &backendConn{stream: stream}
	backendIndex[0].conns = append(backendIndex[0].conns, second)
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Code != 200 || rec.Body.String() != "result" || stream.request == nil || stream.request.Method != methodQuery || string(stream.request.BodyBytes) != "query body" {
		t.Fatalf("QUERY retry failed: status %d, body %q, request %v", rec.Code, rec.Body.String(), stream.request)
	}
	if !first.failed.Load() || first.inflight.Load() != 0 || second.inflight.Load() != 0 {
		t.Fatal("retry did not release backend reservations")
	}
}

func TestHTTPHandlerRejectsTruncatedRequest(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodPost)
	body := newTrackedReadCloser([]byte("short"))
	req.Body, req.ContentLength = body, 10
	conn.stream = nil // A truncated request must not be forwarded.
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Code != http.StatusBadRequest || !body.closed || conn.inflight.Load() != 0 {
		t.Fatalf("truncated request: status=%d closed=%v inflight=%d", rec.Code, body.closed, conn.inflight.Load())
	}
}

func TestCopyHTTPHeadersPreservesValuesAndOwnership(t *testing.T) {
	src := http.Header{"set-cookie": {"a=1", "b=2"}, "X-Trace": {"trace"}, "X-Empty": nil}
	dst := http.Header{"Set-Cookie": {"old"}, "X-Empty": {"old"}, "X-Existing": {"retained"}}
	copyHTTPHeaders(dst, src)
	want := http.Header{"Set-Cookie": {"a=1", "b=2"}, "X-Trace": {"trace"}, "X-Existing": {"retained"}}
	if !reflect.DeepEqual(dst, want) {
		t.Fatalf("copied headers = %#v, want %#v", dst, want)
	}
	src["set-cookie"][0] = "source changed"
	if dst.Get("Set-Cookie") != "a=1" {
		t.Fatal("source mutation changed destination headers")
	}
	dst["Set-Cookie"][1] = "destination changed"
	if src["set-cookie"][1] != "b=2" {
		t.Fatal("destination mutation changed source headers")
	}
	dst["Set-Cookie"] = append(dst["Set-Cookie"], "c=3")
	if dst.Get("X-Trace") != "trace" {
		t.Fatal("append overwrote another header")
	}
}

func TestFilterInternalHTTPHeadersClearsRemovedValues(t *testing.T) {
	wire := []*pb.HTTPHeader{
		{Name: "Content-Type", Values: []string{"text/event-stream"}},
		{Name: "Connection", Values: []string{"X-Backend-Hop"}},
		{Name: "X-Backend-Hop", Values: []string{"removed"}},
		{Name: pb.StreamHeader, Values: []string{"true"}},
	}
	headers := pb.HTTPHeaderFromProto(nil, wire)
	removed := headers["X-Backend-Hop"]
	connection := headers["Connection"]
	filtered := filterInternalHTTPHeaders(headers)
	if filtered.Get("Content-Type") != "text/event-stream" || filtered.Get("X-Backend-Hop") != "" {
		t.Fatalf("unexpected filtered headers: %v", filtered)
	}
	if removed[0] != "" || connection[0] != "" {
		t.Fatal("removed header values are still retained by shared storage")
	}
	if wire[1].Values[0] != "X-Backend-Hop" || wire[2].Values[0] != "removed" {
		t.Fatal("filtering changed the incoming wire message")
	}
}

func TestDeleteHTTPHeaderClearsRemovedValues(t *testing.T) {
	wire := []*pb.HTTPHeader{
		{Name: "Content-Type", Values: []string{"text/plain"}},
		{Name: "X-Request-ID", Values: []string{"backend-id"}},
	}
	headers := pb.HTTPHeaderFromProto(nil, wire)
	removed := headers.Values("X-Request-ID")
	deleteHTTPHeader(headers, "X-Request-ID")
	if removed[0] != "" || headers.Get("Content-Type") != "text/plain" || wire[1].Values[0] != "backend-id" {
		t.Fatal("header removal retained values or changed unrelated data")
	}
}

func TestConcurrentResponsesDoNotMutateWireHeaders(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(fmt.Sprintf("repeated=%v", repeated), func(t *testing.T) {
			headers := http.Header{
				"Content-Type": {"text/plain"}, "Set-Cookie": {"a=1", "b=2"},
				"Connection": {"X-Backend-Hop, keep-alive"}, "X-Backend-Hop": {"removed"},
				pb.StreamHeader: {"false"}, "Via": {"1.0 upstream"},
			}
			resp := &pb.HTTPResponse{Status: http.StatusOK, Body: "body", Headers: pb.HeaderMapFromHTTP(headers)}
			if repeated {
				resp.HeaderValues = pb.HeaderValuesFromHTTP(headers)
			}
			before := pb.HTTPHeaderFromProto(resp.Headers, resp.HeaderValues)
			var wg sync.WaitGroup
			for i := 0; i < 16; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for _, write := range []func(http.ResponseWriter){
						func(w http.ResponseWriter) { writeCachedResponse(w, http.MethodGet, resp) },
						func(w http.ResponseWriter) { writeHTTPResponse(w, resp) },
					} {
						rec := httptest.NewRecorder()
						write(rec)
						got := rec.Header()
						if got.Get("Connection") != "" || got.Get("X-Backend-Hop") != "" || got.Get(pb.StreamHeader) != "" {
							t.Error("transport headers reached the HTTP response")
						}
						if !reflect.DeepEqual(got.Values("Set-Cookie"), before.Values("Set-Cookie")) || !reflect.DeepEqual(got.Values("Via"), []string{"1.0 upstream", "1.1 harp"}) {
							t.Errorf("response values changed: %v", got)
						}
						got["Set-Cookie"][0] = "changed response"
					}
				}()
			}
			wg.Wait()
			if after := pb.HTTPHeaderFromProto(resp.Headers, resp.HeaderValues); !reflect.DeepEqual(after, before) {
				t.Fatal("writing a response mutated shared wire headers")
			}
		})
	}
}

func BenchmarkHTTPHandlerForwarded(b *testing.B) {
	for _, tc := range []struct {
		name, method string
		payload      []byte
	}{
		{"GET", http.MethodGet, nil},
		{"POST-UTF8-64KiB", http.MethodPost, bytes.Repeat([]byte("x"), 64<<10)},
		{"POST-Binary-64KiB", http.MethodPost, bytes.Repeat([]byte{255}, 64<<10)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req, conn := setupCachedRequest(b, tc.method)
			config.EnableCache = false
			config.MaxRequestBodySize = 1 << 20
			response := &pb.HTTPResponse{Status: 200, Body: "reply", Headers: make(map[string]string)}
			for i := 0; i < 8; i++ {
				response.Headers[fmt.Sprintf("X-Response-%d", i)] = "value"
			}
			conn.stream = &cachePathBackendStream{response: response}
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.payload)))
			for b.Loop() {
				if len(tc.payload) > 0 {
					req.Body = io.NopCloser(bytes.NewReader(tc.payload))
					req.ContentLength = int64(len(tc.payload))
				}
				rec := httptest.NewRecorder()
				httpHandler(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("unexpected status %d", rec.Code)
				}
			}
		})
	}
}
