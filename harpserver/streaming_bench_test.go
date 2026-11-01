package harpserver

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func BenchmarkBackendStreamingResponse(b *testing.B) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"UTF8-1KiB", bytes.Repeat([]byte("x"), 1024)},
		{"UTF8-64KiB", bytes.Repeat([]byte("x"), 64<<10)},
		{"Binary-64KiB", bytes.Repeat([]byte{255}, 64<<10)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			server := &BackendServer{}
			route := RouteConfig{Streaming: true, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(tc.body) })}
			stream := &discardProxyClient{}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			request := &pb.HTTPRequest{RequestId: "benchmark", Timestamp: time.Now().UnixNano()}
			var mu sync.Mutex
			b.SetBytes(int64(len(tc.body)))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				server.handleStreamingRequest(stream, request, req, route, &mu)
			}
		})
	}
}
