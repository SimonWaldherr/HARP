package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	for _, method := range []string{http.MethodGet, http.MethodPost} {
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
					if enabled && method == http.MethodGet {
						// A GET body remains part of the cache key.
						conn.stream = nil
						req.Body = io.NopCloser(bytes.NewReader(payload))
						httpHandler(httptest.NewRecorder(), req)
						if metrics.CacheHits.Value() != 1 {
							t.Fatal("repeated GET body did not hit the cache")
						}
						conn.stream = stream
						differentBody := append(bytes.Clone(payload), 'x')
						req.Body = io.NopCloser(bytes.NewReader(differentBody))
						req.ContentLength = int64(len(differentBody))
						httpHandler(httptest.NewRecorder(), req)
						if metrics.CacheMisses.Value() != 2 || !bytes.Equal(stream.request.BodyBytes, differentBody) {
							t.Fatal("different GET body reused the cached response")
						}
					}
				})
			}
		}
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
