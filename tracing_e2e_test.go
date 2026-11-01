package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestTraceAcrossProxyBridgeAndGateway(t *testing.T) {
	isolateServiceRegistry(t)
	oldConfig, oldMetrics, oldRules, oldLimiter, oldSem := config, metrics, allowedRegistrationRules, rateLimiter, requestSem
	config = Config{MaxRequestBodySize: 1024, AllowedRegistration: []AllowedRegistrationRule{{Route: "/.*", Key: "key"}}}
	metrics, allowedRegistrationRules, rateLimiter, requestSem = newTestMetrics(), nil, NewRateLimiter(100), nil
	t.Cleanup(func() {
		config, metrics, allowedRegistrationRules, rateLimiter, requestSem = oldConfig, oldMetrics, oldRules, oldLimiter, oldSem
	})
	previous := otel.GetTracerProvider()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() { otel.SetTracerProvider(previous); _ = provider.Shutdown(context.Background()) })

	upstreamHeaders := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHeaders <- r.Header.Get("Traceparent")
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	received := make(chan []*tracepb.Span, 4)
	collectorServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var data collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &data); err != nil {
			w.WriteHeader(400)
			return
		}
		var spans []*tracepb.Span
		for _, group := range data.ResourceSpans {
			for _, scope := range group.ScopeSpans {
				spans = append(spans, scope.Spans...)
			}
		}
		received <- spans
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collectorServer.Close()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.WaitForHandlers(true))
	pb.RegisterHarpServiceServer(server, &harpService{})
	go server.Serve(lis)
	defer func() { server.Stop(); lis.Close() }()
	path := filepath.Join(t.TempDir(), "harp-gateway")
	build := exec.Command("go", "build", "-o", path, "./cmd/harp-gateway")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build gateway: %v %s", err, output)
	}
	cfg := map[string]any{"name": "trace-test", "proxyURL": lis.Addr().String(), "key": "key", "domain": "example.com", "services": []map[string]string{{"name": "test", "route": "/trace", "upstream": upstream.URL}}}
	data, _ := json.Marshal(cfg)
	configPath := filepath.Join(t.TempDir(), "gateway.json")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	proc := exec.Command(path, "-config", configPath)
	proc.Env = append(os.Environ(), "HARP_TRACING_ENABLED=true", "OTEL_EXPORTER_OTLP_ENDPOINT="+collectorServer.URL, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="+collectorServer.URL+"/v1/traces", "OTEL_EXPORTER_OTLP_HEADERS=", "OTEL_EXPORTER_OTLP_TRACES_HEADERS=", "OTEL_BSP_SCHEDULE_DELAY=50", "OTEL_TRACES_SAMPLER=always_on")
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proc.Process.Kill(); _ = proc.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, _, _ := matchBackend("example.com", "/trace")
		if c != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gateway did not register")
		}
		time.Sleep(10 * time.Millisecond)
	}
	req := httptest.NewRequest("GET", "http://example.com/trace", nil)
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Fatalf("proxy response %d %q", rec.Code, rec.Body.String())
	}
	proxySpans := recorder.Ended()
	if len(proxySpans) != 1 {
		t.Fatalf("proxy spans %v", proxySpans)
	}
	var bridge, gateway *tracepb.Span
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for bridge == nil || gateway == nil {
		select {
		case spans := <-received:
			for _, span := range spans {
				if span.Name == "HARP GET" {
					bridge = span
				}
				if span.Name == "HTTP GET" {
					gateway = span
				}
			}
		case <-timer.C:
			t.Fatalf("missing bridge or gateway spans: bridge=%v gateway=%v", bridge, gateway)
		}
	}
	proxyID := proxySpans[0].SpanContext().SpanID()
	if string(bridge.ParentSpanId) != string(proxyID[:]) || string(gateway.ParentSpanId) != string(bridge.SpanId) || string(gateway.TraceId) != string(bridge.TraceId) {
		t.Fatal("broken proxy → bridge → gateway trace chain")
	}
	if got := <-upstreamHeaders; len(got) < 55 || got[36:52] != fmt.Sprintf("%x", gateway.SpanId) {
		t.Fatalf("upstream traceparent %q does not carry gateway span", got)
	}
}
