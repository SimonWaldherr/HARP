package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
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
	ch.ch <- s.response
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
	headers := forwardedRequestHeaders(req)
	deleteHTTPHeader(headers, "Authorization")
	cacheStore.Set(getCacheKey(http.MethodGet, req.Host, req.URL.String(), headers, nil), &pb.HTTPResponse{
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

func TestHTTPHandlerConcurrentCacheHits(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	conn.stream = nil
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			request := req.Clone(req.Context())
			id := fmt.Sprintf("request-%d", i)
			request.Header.Set("X-Request-ID", id)
			rec := httptest.NewRecorder()
			httpHandler(rec, request)
			if rec.Code != http.StatusOK || rec.Body.String() != "cached body" || rec.Header().Get("X-Request-ID") != id {
				t.Errorf("unexpected cached response: %d %q", rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()
	if metrics.CacheHits.Value() != 32 || conn.inflight.Load() != 0 {
		t.Fatal("concurrent cache hits did not balance counters")
	}
}

func TestHTTPHandlerCacheMissPreservesWireHeaders(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	req.Header.Set("X-Request-ID", "caller-request-id")
	req.Header["authorization"] = []string{"Bearer must-not-be-forwarded"}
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

func TestHTTPHandlerCacheDistinguishesRepeatedRequestHeaders(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Body: "first"}}
	conn.stream = stream
	first := httptest.NewRecorder()
	httpHandler(first, req)
	if first.Body.String() != "first" {
		t.Fatal("first response was not forwarded")
	}
	req.Header["Accept"][1] = "image/png"
	stream.response = &pb.HTTPResponse{Status: http.StatusOK, Body: "second"}
	second := httptest.NewRecorder()
	httpHandler(second, req)
	if second.Body.String() != "second" || metrics.CacheMisses.Value() != 2 {
		t.Fatal("different repeated header values shared a cache entry")
	}
	conn.stream = nil
	third := httptest.NewRecorder()
	httpHandler(third, req)
	if third.Body.String() != "second" || metrics.CacheHits.Value() != 1 {
		t.Fatal("identical repeated header values failed to reuse the cache")
	}
}

func TestHTTPHandlerCacheSeparatesRequestHosts(t *testing.T) {
	req, first := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	first.stream = &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Body: "first host"}}
	route := registeredRoute{path: "/cached", domainPattern: regexp.MustCompile(`^other\.example$`), username: "user", password: "secret"}
	second := &backendConn{stream: &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Body: "second host"}}}
	pool := &backendPool{route: route, conns: []*backendConn{second}}
	backends["other"] = pool
	backendIndex = append(backendIndex, pool)
	backendPathIndex["/cached"] = append(backendPathIndex["/cached"], pool)
	backendIndexedPools++
	req.URL.Scheme, req.URL.Host = "", "" // Incoming requests use origin-form URLs.
	req.Header.Set("X-Forwarded-Host", "shared.example")
	firstResponse := httptest.NewRecorder()
	httpHandler(firstResponse, req)
	if firstResponse.Body.String() != "first host" {
		t.Fatal("first host did not reach its backend")
	}
	req.Host = "other.example"
	secondResponse := httptest.NewRecorder()
	httpHandler(secondResponse, req)
	if secondResponse.Body.String() != "second host" || metrics.CacheMisses.Value() != 2 {
		t.Fatal("different request hosts shared a cache entry")
	}
}

func TestHTTPHandlerCachedResponseKeepsRequestIDAndVia(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	conn.stream = &cachePathBackendStream{response: &pb.HTTPResponse{
		Status: http.StatusOK, Body: "body", Headers: map[string]string{"Via": "1.0 upstream", "X-Request-Id": "backend-id"},
	}}
	for _, id := range []string{"first-request", "second-request"} {
		req.Header.Set("X-Request-ID", id)
		rec := httptest.NewRecorder()
		httpHandler(rec, req)
		if got := rec.Header().Get("X-Request-ID"); got != id {
			t.Fatalf("request ID = %q, want %q", got, id)
		}
		if got := rec.Header().Values("Via"); len(got) != 2 || got[0] != "1.0 upstream" || got[1] != "1.1 harp" {
			t.Fatalf("unexpected Via headers: %v", got)
		}
	}
	if metrics.CacheHits.Value() != 1 {
		t.Fatal("second request did not use the cached response")
	}
}

func TestHTTPHandlerBypassesCacheForSensitiveRequests(t *testing.T) {
	for name, headers := range map[string]http.Header{
		"cookie":        {"Cookie": {"session=secret"}},
		"no-cache":      {"Cache-Control": {"no-cache"}},
		"no-store":      {"Cache-Control": {"no-store"}},
		"pragma":        {"Pragma": {"no-cache"}},
		"max-age":       {"Cache-Control": {"max-age=0"}},
		"range":         {"Range": {"bytes=0-2"}},
		"if-none-match": {"If-None-Match": {`"etag"`}},
		"if-match":      {"If-Match": {`"etag"`}},
		"if-modified":   {"If-Modified-Since": {"Wed, 21 Oct 2015 07:28:00 GMT"}},
		"if-unmodified": {"If-Unmodified-Since": {"Wed, 21 Oct 2015 07:28:00 GMT"}},
	} {
		t.Run(name, func(t *testing.T) {
			req, conn := setupCachedRequest(t, http.MethodGet)
			cacheStore.Clear()
			for key, values := range headers {
				req.Header[key] = values
			}
			stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Body: "first"}}
			conn.stream = stream
			httpHandler(httptest.NewRecorder(), req)
			stream.response = &pb.HTTPResponse{Status: http.StatusOK, Body: "second"}
			rec := httptest.NewRecorder()
			httpHandler(rec, req)
			if rec.Body.String() != "second" || cacheStore.Size() != 0 {
				t.Fatal("sensitive request was served from or stored in cache")
			}
		})
	}
}

func TestHTTPHandlerDoesNotCachePrivateResponses(t *testing.T) {
	for name, response := range map[string]*pb.HTTPResponse{
		"no-store":           {Status: 200, Headers: map[string]string{"Cache-Control": "public, no-store"}},
		"private":            {Status: 200, Headers: map[string]string{"Cache-Control": "PRIVATE=\"Set-Cookie\""}},
		"spaced-private":     {Status: 200, Headers: map[string]string{"Cache-Control": "private = \"Set-Cookie\""}},
		"unknown-directive":  {Status: 200, Headers: map[string]string{"Cache-Control": "custom-policy=1"}},
		"malformed-policy":   {Status: 200, Headers: map[string]string{"Cache-Control": `"no-store"`}},
		"no-cache":           {Status: 200, Headers: map[string]string{"Cache-Control": "no-cache"}},
		"pragma":             {Status: 200, Headers: map[string]string{"Pragma": "no-cache"}},
		"max-age":            {Status: 200, Headers: map[string]string{"Cache-Control": "max-age=1"}},
		"expires":            {Status: 200, Headers: map[string]string{"Expires": "Wed, 21 Oct 2015 07:28:00 GMT"}},
		"set-cookie":         {Status: 200, Headers: map[string]string{"Set-Cookie": "sid=secret"}},
		"set-cookie2":        {Status: 200, Headers: map[string]string{"Set-Cookie2": "sid=secret"}},
		"invalid-public":     {Status: 200, Headers: map[string]string{"Cache-Control": "public=private"}},
		"vary-star":          {Status: 200, Headers: map[string]string{"Vary": "*"}},
		"vary-client-ip":     {Status: 200, Headers: map[string]string{"Vary": "X-Forwarded-For"}},
		"vary-traceparent":   {Status: 200, Headers: map[string]string{"Vary": "traceparent"}},
		"vary-tracestate":    {Status: 200, Headers: map[string]string{"Vary": "tracestate"}},
		"partial":            {Status: http.StatusPartialContent},
		"server-error":       {Status: http.StatusBadGateway},
		"repeated":           {Status: 200, HeaderValues: []*pb.HTTPHeader{{Name: "Cache-Control", Values: []string{"public", "no-store"}}}},
		"legacy-only-policy": {Status: 200, Headers: map[string]string{"Cache-Control": "no-store"}, HeaderValues: []*pb.HTTPHeader{{Name: "Content-Type", Values: []string{"text/plain"}}}},
		"duplicate-policy":   {Status: 200, HeaderValues: []*pb.HTTPHeader{{Name: "Cache-Control", Values: []string{"no-store"}}, {Name: "Cache-Control"}}},
		"hop-no-store":       {Status: 200, Headers: map[string]string{"Connection": "Cache-Control", "Cache-Control": "no-store"}},
		"vary-directive":     {Status: 200, Headers: map[string]string{"Vary": "Cache-Control"}},
	} {
		t.Run(name, func(t *testing.T) {
			req, conn := setupCachedRequest(t, http.MethodGet)
			cacheStore.Clear()
			conn.stream = &cachePathBackendStream{response: response}
			httpHandler(httptest.NewRecorder(), req)
			if cacheStore.Size() != 0 {
				t.Fatal("response was stored despite cache restrictions")
			}
		})
	}
}

func TestHTTPHandlerCachesPublicResponse(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	conn.stream = &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Headers: map[string]string{"Cache-Control": "public, no-transform"}}}
	httpHandler(httptest.NewRecorder(), req)
	if cacheStore.Size() != 1 {
		t.Fatal("public response was not cached")
	}
}

func TestHTTPHandlerBypassesCacheForForwardedAuthorization(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	backends["cached"].route.password = ""
	req.Header.Set("Authorization", "Bearer secret")
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Body: "first"}}
	conn.stream = stream
	httpHandler(httptest.NewRecorder(), req)
	stream.response = &pb.HTTPResponse{Status: http.StatusOK, Body: "second"}
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Body.String() != "second" || cacheStore.Size() != 0 || stream.request.Headers["Authorization"] != "Bearer secret" {
		t.Fatal("forwarded authorization was cached or lost")
	}
}

func TestHTTPHandlerBypassesCacheForNoncanonicalHeaderNames(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	cacheStore.Clear()
	req.Header["accept"] = []string{"other"}
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Body: "first"}}
	conn.stream = stream
	httpHandler(httptest.NewRecorder(), req)
	stream.response = &pb.HTTPResponse{Status: http.StatusOK, Body: "second"}
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Body.String() != "second" || cacheStore.Size() != 0 {
		t.Fatal("noncanonical header map was cached")
	}
}

func TestHTTPHandlerOnlyIfCached(t *testing.T) {
	for _, tc := range []struct {
		name      string
		directive string
		clear     bool
		want      int
	}{
		{name: "hit", directive: "only-if-cached", want: http.StatusOK},
		{name: "miss", directive: "only-if-cached", clear: true, want: http.StatusGatewayTimeout},
		{name: "no-cache", directive: "only-if-cached, no-cache", want: http.StatusGatewayTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, conn := setupCachedRequest(t, http.MethodGet)
			if tc.clear {
				cacheStore.Clear()
			}
			req.Header.Set("Cache-Control", tc.directive)
			conn.stream = nil // The request must not reach the backend.
			rec := httptest.NewRecorder()
			httpHandler(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestHTTPHandlerNoCacheBypassesExistingEntry(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	req.Header.Set("Cache-Control", "no-cache")
	conn.stream = &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Body: "fresh"}}
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Body.String() != "fresh" || metrics.CacheHits.Value() != 0 {
		t.Fatal("no-cache request reused an existing entry")
	}
}

func TestHTTPHandlerIgnoresInvalidCachedResponse(t *testing.T) {
	for _, invalid := range []*pb.HTTPResponse{nil, {Status: 1000}} {
		req, conn := setupCachedRequest(t, http.MethodGet)
		headers := forwardedRequestHeaders(req)
		deleteHTTPHeader(headers, "Authorization")
		key := getCacheKey(http.MethodGet, req.Host, req.URL.String(), headers, nil)
		cacheStore.Set(key, invalid)
		conn.stream = &cachePathBackendStream{response: &pb.HTTPResponse{Status: http.StatusOK, Body: "fresh"}}
		rec := httptest.NewRecorder()
		httpHandler(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "fresh" || metrics.CacheHits.Value() != 0 {
			t.Fatal("invalid cached response was returned")
		}
	}
}

func TestHTTPHandlerRejectsInvalidBackendStatus(t *testing.T) {
	for _, status := range []int32{-1, 0, 99, 100, 101, 103, 199, 1000} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			req, conn := setupCachedRequest(t, http.MethodGet)
			cacheStore.Clear()
			conn.stream = &cachePathBackendStream{response: &pb.HTTPResponse{Status: status}}
			rec := httptest.NewRecorder()
			httpHandler(rec, req)
			if rec.Code != http.StatusBadGateway || cacheStore.Size() != 0 {
				t.Fatalf("status = %d, cache size = %d", rec.Code, cacheStore.Size())
			}
		})
	}
}

func TestWebSocketFallbackRejectsInvalidBackendStatus(t *testing.T) {
	for _, status := range []int32{-1, 0, 99, 100, 101, 103, 199, 1000} {
		rec := httptest.NewRecorder()
		writeHTTPResponse(rec, &pb.HTTPResponse{Status: status})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status %d produced %d", status, rec.Code)
		}
	}
}

func TestWebSocketFallbackPreservesEdgeRequestID(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Request-ID", "edge-id")
	writeHTTPResponse(rec, &pb.HTTPResponse{Status: http.StatusOK, Headers: map[string]string{"X-Request-Id": "backend-id"}})
	if got := rec.Header().Get("X-Request-ID"); got != "edge-id" {
		t.Fatalf("request ID = %q, want edge-id", got)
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
