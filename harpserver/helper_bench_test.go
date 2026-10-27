package harpserver

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func BenchmarkRemoteHelperSendResponse(b *testing.B) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"UTF8-1KiB", strings.Repeat("x", 1<<10)},
		{"UTF8-64KiB", strings.Repeat("x", 64<<10)},
		{"Binary-64KiB", strings.Repeat("\xff", 64<<10)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			helper := &RemoteHelper{}
			stream := &discardProxyClient{}
			req := &pb.HTTPRequest{RequestId: "benchmark"}
			headers := map[string]string{"Content-Type": "text/plain", "X-Source": "benchmark"}
			started := time.Now()
			var sendMu sync.Mutex
			b.SetBytes(int64(len(tc.body)))
			b.ReportAllocs()
			for b.Loop() {
				if err := helper.sendResponse(stream, req, started, http.StatusOK, headers, tc.body, &sendMu); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
