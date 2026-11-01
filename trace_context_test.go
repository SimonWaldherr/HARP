package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func TestTraceContextForwarded(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodGet)
	config.EnableCache = false
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	req.Header.Set("Tracestate", "vendor=value")
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: 200}}
	conn.stream = stream
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Code != http.StatusOK || stream.request == nil {
		t.Fatalf("forward failed: status %d", rec.Code)
	}
	headers := pb.HTTPHeaderFromProto(stream.request.Headers, stream.request.HeaderValues)
	for _, name := range []string{"Traceparent", "Tracestate"} {
		if headers.Get(name) != req.Header.Get(name) {
			t.Errorf("%s = %q, want %q", name, headers.Get(name), req.Header.Get(name))
		}
	}
}

func TestTraceContextCORSPreflight(t *testing.T) {
	oldConfig, oldMetrics := config, metrics
	config.EnableCORS = true
	metrics = newTestMetrics()
	t.Cleanup(func() { config, metrics = oldConfig, oldMetrics })
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/", nil)
	req.Header.Set("Access-Control-Request-Method", "QUERY")
	req.Header.Set("Access-Control-Request-Headers", "traceparent,tracestate")
	httpHandler(rec, req)
	allowed := rec.Header().Values("Access-Control-Allow-Headers")
	if rec.Code != http.StatusNoContent || len(allowed) != 1 || !strings.Contains(allowed[0], "traceparent") || !strings.Contains(allowed[0], "tracestate") {
		t.Fatalf("preflight status %d, allowed headers %v", rec.Code, allowed)
	}
}
