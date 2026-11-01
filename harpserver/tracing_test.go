package harpserver

import (
	"net/http"
	"sync"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestBackendTracePropagation(t *testing.T) {
	previous := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(t.Context()) })
	server := &BackendServer{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		span := trace.SpanContextFromContext(r.Context())
		if span.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" || r.Header.Get("Traceparent") == "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" {
			t.Errorf("backend did not receive its trace: %v %q", span, r.Header.Get("Traceparent"))
		}
	})}
	server.handleRequest(&stubProxyClient{}, &pb.HTTPRequest{Method: "GET", Url: "/", RequestId: "1", Headers: map[string]string{"Traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}}, nil, &sync.Mutex{}, nil, nil)
	spans := recorder.Ended()
	if len(spans) != 1 || spans[0].Parent().SpanID().String() != "00f067aa0ba902b7" {
		t.Fatalf("incorrect backend parent: %v", spans)
	}
}

func TestHelperTracePropagation(t *testing.T) {
	previous := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(t.Context()) })
	helper := &RemoteHelper{}
	routes := map[string]HelperRoute{"/": {Handler: func(r *http.Request) (int, map[string]string, string) {
		if trace.SpanContextFromContext(r.Context()).TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" {
			t.Error("trace context missing")
		}
		return 200, nil, "ok"
	}}}
	helper.handleRequest(&stubProxyClient{}, &pb.HTTPRequest{Method: "GET", Url: "/", RequestId: "1", Headers: map[string]string{"Traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}}, routes, &sync.Mutex{})
	spans := recorder.Ended()
	if len(spans) != 1 || spans[0].Parent().SpanID().String() != "00f067aa0ba902b7" {
		t.Fatalf("incorrect helper parent: %v", spans)
	}
}
