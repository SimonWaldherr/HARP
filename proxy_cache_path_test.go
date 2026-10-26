package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
)

type cachePathBackendStream struct {
	pb.HarpService_ProxyServer
	request  *pb.HTTPRequest
	response *pb.HTTPResponse
}

func (s *cachePathBackendStream) Send(msg *pb.ServerMessage) error {
	s.request = msg.GetHttpRequest()
	ch, ok := pendingResponses.Get(s.request.RequestId)
	if !ok {
		return fmt.Errorf("request was not registered before sending")
	}
	ch <- s.response
	return nil
}

// A nil stream deliberately makes accidental forwarding fail in cached tests.
func setupCachedRequest(tb testing.TB, method string) (*http.Request, *backendConn) {
	tb.Helper()
	oldConfig, oldMetrics, oldCache := config, metrics, cacheStore
	oldLimiter, oldSem := rateLimiter, requestSem
	oldBackends, oldIndex := backends, backendIndex
	oldPaths, oldCount := backendPathIndex, backendIndexedPools
	tb.Cleanup(func() {
		config, metrics, cacheStore = oldConfig, oldMetrics, oldCache
		rateLimiter, requestSem = oldLimiter, oldSem
		backends, backendIndex = oldBackends, oldIndex
		backendPathIndex, backendIndexedPools = oldPaths, oldCount
	})
	config = Config{EnableCache: true, CacheTTL: "1h", MaxRequestBodySize: 1024}
	metrics = newTestMetrics()
	cacheStore = NewMemoryCache()
	rateLimiter = NewRateLimiter(100)
	requestSem = nil
	conn := &backendConn{}
	route := registeredRoute{
		path: "/cached", domainPattern: regexp.MustCompile(`^example\.com$`),
		username: "user", password: "secret", metrics: metrics.routeMetricsFor("/cached"),
	}
	pool := &backendPool{route: route, conns: []*backendConn{conn}}
	backends = map[string]*backendPool{"cached": pool}
	backendIndex = []*backendPool{pool}
	backendPathIndex = map[string][]*backendPool{"/cached": {pool}}
	backendIndexedPools = 1
	req := httptest.NewRequest(method, "http://example.com/cached", nil)
	req.SetBasicAuth("user", "secret")
	req.Header.Add("Accept", "text/plain")
	req.Header.Add("Accept", "application/json")
	headers := pb.HeaderMapFromHTTP(forwardedRequestHeaders(req))
	delete(headers, "Authorization")
	cacheStore.Set(getCacheKey(http.MethodGet, req.URL.String(), headers, ""), &pb.HTTPResponse{
		Status: 200, Body: "cached body", Headers: map[string]string{"Content-Type": "text/plain"},
	})
	return req, conn
}

func TestHTTPHandlerCacheHit(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			req, conn := setupCachedRequest(t, method)
			for _, requestID := range []string{"", "caller-request-id"} {
				req.Header.Set("X-Request-ID", requestID)
				rec := httptest.NewRecorder()
				httpHandler(rec, req)
				if rec.Code != http.StatusOK || rec.Header().Get("X-Request-ID") == "" {
					t.Fatalf("bad cached response: %d %v", rec.Code, rec.Header())
				}
				if requestID != "" && rec.Header().Get("X-Request-ID") != requestID {
					t.Fatal("caller request ID was lost")
				}
				if method == http.MethodGet && rec.Body.String() != "cached body" {
					t.Fatal("cached GET body was lost")
				}
				if method == http.MethodHead && (rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "11") {
					t.Fatal("cached HEAD did not preserve GET metadata")
				}
			}
			if metrics.CacheHits.Value() != 2 || metrics.InflightRequests.Value() != 0 || conn.inflight.Load() != 0 {
				t.Fatal("cached requests did not balance counters")
			}
			// A cache hit must still require route authentication.
			req.Header.Del("Authorization")
			rec := httptest.NewRecorder()
			httpHandler(rec, req)
			if rec.Code != http.StatusUnauthorized || metrics.CacheHits.Value() != 2 {
				t.Fatal("cache bypassed route authentication")
			}
		})
	}
}

func TestHTTPHandlerCacheMissPreservesWireHeaders(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	req.Header.Set("X-Request-ID", "caller-request-id")
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: 200, Body: "backend body"}}
	conn.stream = stream
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Code != 200 || rec.Body.String() != "backend body" {
		t.Fatalf("bad forwarded response: %d %q", rec.Code, rec.Body.String())
	}
	wire := stream.request
	if wire == nil || wire.RequestId == "" || wire.RequestId == "caller-request-id" {
		t.Fatal("forwarding lost its independent internal request ID")
	}
	headers := pb.HTTPHeaderFromProto(wire.Headers, wire.HeaderValues)
	if wire.Headers["Authorization"] != "" || headers.Get("Authorization") != "" {
		t.Fatal("route credentials were forwarded")
	}
	if headers.Get("X-Request-ID") != "caller-request-id" || len(headers.Values("Accept")) != 2 {
		t.Fatal("request tracing or repeated headers were lost")
	}
	if _, ok := pendingResponses.Get(wire.RequestId); ok {
		t.Fatal("completed request remains pending")
	}
	if conn.inflight.Load() != 0 || metrics.InflightRequests.Value() != 0 {
		t.Fatal("forwarded request leaked its reservation")
	}
	// The next request must use the newly cached response without a backend send.
	conn.stream = nil
	httpHandler(httptest.NewRecorder(), req)
	if metrics.CacheHits.Value() != 1 || metrics.CacheMisses.Value() != 1 {
		t.Fatal("forwarded response was not cached")
	}
}

func TestHTTPHandlerDoesNotCacheWorkerOverload(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusServiceUnavailable, Body: "busy"}}
	conn.stream = stream
	first := httptest.NewRecorder()
	httpHandler(first, req)
	if first.Code != http.StatusServiceUnavailable || cacheStore.Size() != 0 {
		t.Fatal("temporary overload was cached")
	}
	stream.response = &pb.HTTPResponse{Status: http.StatusOK, Body: "recovered"}
	second := httptest.NewRecorder()
	httpHandler(second, req)
	if second.Code != http.StatusOK || second.Body.String() != "recovered" || metrics.CacheMisses.Value() != 2 {
		t.Fatal("recovered backend was not queried after overload")
	}
}

func TestBodylessResponseMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, method, legacy, explicitLength, wantLength string
		binary                                           []byte
		status                                           int32
	}{
		{name: "legacy UTF-8", method: "HEAD", legacy: "ä", status: 200, wantLength: "2"},
		{name: "binary preferred", method: "HEAD", legacy: "ignored", binary: []byte{0, 255, 1}, status: 200, wantLength: "3"},
		{name: "empty binary preferred", method: "HEAD", legacy: "ignored", binary: []byte{}, status: 200, wantLength: "0"},
		{name: "explicit length", method: "HEAD", legacy: "short", status: 200, explicitLength: "1234", wantLength: "1234"},
		{name: "no content", method: "GET", legacy: "ignored", status: 204},
		{name: "not modified", method: "GET", legacy: "ignored", status: 304},
	} {
		for _, cached := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/cached=%v", tc.name, cached), func(t *testing.T) {
				resp := &pb.HTTPResponse{Status: tc.status, Body: tc.legacy, BodyBytes: tc.binary}
				if tc.explicitLength != "" {
					resp.Headers = map[string]string{"Content-Length": tc.explicitLength}
				}
				rec := httptest.NewRecorder()
				if cached {
					writeCachedResponse(rec, tc.method, resp)
				} else {
					req, conn := setupCachedRequest(t, tc.method)
					cacheStore.Clear()
					conn.stream = &cachePathBackendStream{response: resp}
					httpHandler(rec, req)
				}
				if rec.Code != int(tc.status) || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != tc.wantLength {
					t.Fatalf("unexpected response: %d, %d body bytes, length %q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length"))
				}
			})
		}
	}
}

func BenchmarkHTTPHandlerCacheHit(b *testing.B) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		b.Run(method, func(b *testing.B) {
			req, _ := setupCachedRequest(b, method)
			b.ReportAllocs()
			for b.Loop() {
				httpHandler(httptest.NewRecorder(), req)
			}
		})
	}
}

func BenchmarkHTTPHandlerCacheHitParallel(b *testing.B) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		b.Run(method, func(b *testing.B) {
			req, _ := setupCachedRequest(b, method)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(p *testing.PB) {
				request := req.Clone(req.Context())
				for p.Next() {
					httpHandler(httptest.NewRecorder(), request)
				}
			})
		})
	}
}

func BenchmarkCachedLegacyHEAD(b *testing.B) {
	resp := &pb.HTTPResponse{Status: http.StatusOK, Body: strings.Repeat("x", 1<<20)}
	b.ReportAllocs()
	for b.Loop() {
		writeCachedResponse(httptest.NewRecorder(), http.MethodHead, resp)
	}
}
