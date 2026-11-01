package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestProxyTraceParentAndCacheEvent(t *testing.T) {
	previous := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(t.Context()) })
	req, conn := setupCachedRequest(t, "GET")
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	cacheStore.Clear()
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: 200}}
	conn.stream = stream
	httpHandler(httptest.NewRecorder(), req)
	spans := recorder.Ended()
	if len(spans) != 1 || spans[0].Parent().SpanID().String() != "00f067aa0ba902b7" || spans[0].SpanContext().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("incorrect server trace: %v", spans)
	}
	forwarded := pb.HTTPHeaderFromProto(stream.request.Headers, stream.request.HeaderValues).Get("Traceparent")
	if forwarded == req.Header.Get("Traceparent") || forwarded == "" || len(spans[0].Events()) != 1 || spans[0].Events()[0].Name != "cache.miss" {
		t.Fatalf("trace not propagated or cache event missing: %q %v", forwarded, spans[0].Events())
	}
}

func TestProxyTraceReportsRejectionAndBackendError(t *testing.T) {
	previous := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(t.Context()) })
	req, conn := setupCachedRequest(t, "GET")
	config.EnableCache = false
	conn.stream = &cachePathBackendStream{response: &pb.HTTPResponse{Status: 503}}
	httpHandler(httptest.NewRecorder(), req)
	req.Method = http.MethodPost
	backendIndex[0].route.methods = []string{http.MethodGet}
	httpHandler(httptest.NewRecorder(), req)
	spans := recorder.Ended()
	if len(spans) != 2 || spans[0].Status().Code != codes.Error || spans[1].Status().Code == codes.Error {
		t.Fatalf("unexpected span statuses: %v", spans)
	}
	for i, want := range []int64{503, 405} {
		found := false
		for _, attr := range spans[i].Attributes() {
			if string(attr.Key) == "http.response.status_code" && attr.Value.AsInt64() == want {
				found = true
			}
		}
		if !found {
			t.Errorf("span %d missing status %d: %v", i, want, spans[i].Attributes())
		}
	}
}
