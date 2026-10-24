package harpserver

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

type discardProxyClient struct{ stubProxyClient }

func (*discardProxyClient) Send(*pb.ClientMessage) error { return nil }

func TestResponseRecorderReset(t *testing.T) {
	for _, size := range []int{1024, maxPooledResponseCapacity, maxPooledResponseCapacity + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			recorder := newResponseRecorder()
			recorder.Header().Set("X-Previous", "private")
			recorder.WriteHeader(http.StatusCreated)
			recorder.Write(bytes.Repeat([]byte("x"), size))
			resetResponseRecorder(recorder)
			if recorder.Body.Len() != 0 || recorder.Body.Cap() > maxPooledResponseCapacity || len(recorder.Header()) != 0 || recorder.code != http.StatusOK {
				t.Fatalf("recorder retained old response state: %v", recorder)
			}
		})
	}
}

func TestPooledResponseDoesNotAliasWireMessage(t *testing.T) {
	stream := &stubProxyClient{}
	server := &BackendServer{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte{0, 255, 128})
	})}
	server.handleRequest(stream, &pb.HTTPRequest{Method: "GET", Url: "/api", RequestId: "first"}, nil, &sync.Mutex{}, nil, nil)
	first := stream.sent.GetHttpResponse()
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("second")) })
	server.handleRequest(stream, &pb.HTTPRequest{Method: "GET", Url: "/api", RequestId: "second"}, nil, &sync.Mutex{}, nil, nil)
	second := stream.sent.GetHttpResponse()
	if first.Status != http.StatusCreated || !bytes.Equal(first.BodyBytes, []byte{0, 255, 128}) || len(pb.HTTPHeaderFromProto(first.Headers, first.HeaderValues).Values("Set-Cookie")) != 2 {
		t.Fatalf("reusing recorder changed an already sent message: %v", first)
	}
	if second.Status != http.StatusOK || second.Body != "second" || len(second.HeaderValues) != 0 {
		t.Fatalf("next response inherited old recorder state: %v", second)
	}
}

func BenchmarkBackendBufferedResponse(b *testing.B) {
	for _, size := range []int{1024, 64 << 10} {
		for _, parallel := range []bool{false, true} {
			b.Run(fmt.Sprintf("Bytes%d/Parallel%v", size, parallel), func(b *testing.B) {
				payload := bytes.Repeat([]byte("x"), size)
				server := &BackendServer{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Add("Set-Cookie", "a=1")
					w.Header().Add("Set-Cookie", "b=2")
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write(payload)
				})}
				stream := &discardProxyClient{}
				req := &pb.HTTPRequest{Method: "GET", Url: "/api", RequestId: "bench", Timestamp: time.Now().UnixNano()}
				var sendMu sync.Mutex
				b.SetBytes(int64(size))
				b.ReportAllocs()
				b.ResetTimer()
				if parallel {
					b.RunParallel(func(p *testing.PB) {
						for p.Next() {
							server.handleRequest(stream, req, nil, &sendMu, nil, nil)
						}
					})
				} else {
					for b.Loop() {
						server.handleRequest(stream, req, nil, &sendMu, nil, nil)
					}
				}
			})
		}
	}
}
