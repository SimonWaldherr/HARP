package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func TestCachedResponseOwnsBody(t *testing.T) {
	for _, tc := range []struct {
		name, legacy string
		binary       []byte
		want         []byte
		wantLegacy   string
	}{
		{name: "matching UTF-8", legacy: "Grüße", binary: []byte("Grüße"), want: []byte("Grüße"), wantLegacy: "Grüße"},
		{name: "different fields", legacy: "old", binary: []byte("new"), want: []byte("new"), wantLegacy: "new"},
		{name: "binary", legacy: "old", binary: []byte{0, 255, 128}, want: []byte{0, 255, 128}},
		{name: "explicit empty", legacy: "old", binary: []byte{}, want: []byte{}},
		{name: "legacy only", legacy: "legacy", want: []byte("legacy"), wantLegacy: "legacy"},
		{name: "invalid legacy", legacy: string([]byte{255}), want: []byte{255}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, conn := setupCachedRequest(t, http.MethodGet)
			cacheStore.Clear()
			resp := &pb.HTTPResponse{Status: http.StatusOK, Body: tc.legacy, BodyBytes: bytes.Clone(tc.binary)}
			conn.stream = &cachePathBackendStream{response: resp}
			first := httptest.NewRecorder()
			httpHandler(first, req)
			if !bytes.Equal(first.Body.Bytes(), tc.want) {
				t.Fatalf("forwarded body = %x, want %x", first.Body.Bytes(), tc.want)
			}
			for i := range resp.BodyBytes {
				resp.BodyBytes[i] = 0
			}
			resp.Body = "changed"
			conn.stream = nil
			second := httptest.NewRecorder()
			httpHandler(second, req)
			if !bytes.Equal(second.Body.Bytes(), tc.want) || metrics.CacheHits.Value() != 1 {
				t.Fatalf("cached body = %x, want %x", second.Body.Bytes(), tc.want)
			}
			for _, item := range cacheStore.(*MemoryCache).items {
				if item.resp.Body != tc.wantLegacy {
					t.Fatalf("cached legacy body = %q, want %q", item.resp.Body, tc.wantLegacy)
				}
			}
		})
	}
}

type benchmarkMissCache struct{ last *pb.HTTPResponse }

func (*benchmarkMissCache) Get(string) (*pb.HTTPResponse, bool)   { return nil, false }
func (c *benchmarkMissCache) Set(_ string, resp *pb.HTTPResponse) { c.last = resp }
func (*benchmarkMissCache) Delete(string)                         {}
func (*benchmarkMissCache) Clear()                                {}
func (*benchmarkMissCache) Size() int                             { return 0 }

func BenchmarkHTTPHandlerCacheFill(b *testing.B) {
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"UTF8-1KiB", bytes.Repeat([]byte("x"), 1<<10)},
		{"UTF8-64KiB", bytes.Repeat([]byte("x"), 64<<10)},
		{"Binary-64KiB", bytes.Repeat([]byte{255}, 64<<10)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req, conn := setupCachedRequest(b, http.MethodGet)
			cacheStore = &benchmarkMissCache{}
			conn.stream = &cachePathBackendStream{response: &pb.HTTPResponse{
				Status: http.StatusOK, Body: pb.BodyStringForLegacy(tc.body), BodyBytes: tc.body,
			}}
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.body)))
			for b.Loop() {
				rec := httptest.NewRecorder()
				httpHandler(rec, req)
				if rec.Code != http.StatusOK || rec.Body.Len() != len(tc.body) {
					b.Fatalf("unexpected cached response: %d/%d", rec.Code, rec.Body.Len())
				}
			}
		})
	}
}
