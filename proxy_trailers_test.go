package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
)

type trailerBackendStream struct {
	pb.HarpService_ProxyServer
	requests  int
	request   *pb.HTTPRequest
	streaming bool
}

func (s *trailerBackendStream) Send(msg *pb.ServerMessage) error {
	s.requests++
	s.request = msg.GetHttpRequest()
	pending, _ := pendingResponses.Get(s.request.RequestId)
	if s.streaming {
		pending.ch <- &pb.HTTPResponse{Status: 200, BodyBytes: []byte("result"), Headers: map[string]string{pb.StreamHeader: "1"}}
		pending.ch <- &pb.HTTPResponse{Status: 200, Headers: map[string]string{pb.StreamHeader: "1", pb.StreamEndHeader: "1"}, Trailers: []*pb.HTTPHeader{{Name: "Content-Digest", Values: []string{"digest"}}}}
	} else {
		pending.ch <- &pb.HTTPResponse{Status: 200, BodyBytes: []byte("result"), Trailers: []*pb.HTTPHeader{{Name: "Content-Digest", Values: []string{"digest"}}}}
	}
	return nil
}

func TestHTTPBridgeTrailersRoundTrip(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "buffered", true: "streaming"}[streaming], func(t *testing.T) {
			_, conn := setupCachedRequest(t, http.MethodGet)
			conn.supportsHTTPTrailers = true
			cacheStore.Clear()
			stream := &trailerBackendStream{streaming: streaming}
			conn.stream = stream
			server := httptest.NewServer(http.HandlerFunc(httpHandler))
			defer server.Close()
			for range 2 {
				req, err := http.NewRequest(http.MethodGet, server.URL+"/cached", strings.NewReader("body"))
				if err != nil {
					t.Fatal(err)
				}
				req.Host = "example.com"
				req.SetBasicAuth("user", "secret")
				req.ContentLength = -1
				req.Trailer = http.Header{"Content-Digest": {"request-digest"}}
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != 200 || string(body) != "result" || resp.Trailer.Get("Content-Digest") != "digest" {
					t.Fatalf("status=%d body=%q trailers=%v err=%v", resp.StatusCode, body, resp.Trailer, err)
				}
			}
			if stream.requests != 2 || pb.HTTPHeaderFromProto(nil, stream.request.Trailers).Get("Content-Digest") != "request-digest" || metrics.CacheHits.Value() != 0 {
				t.Fatalf("requests=%d last=%v hits=%d", stream.requests, stream.request, metrics.CacheHits.Value())
			}
		})
	}
}

func TestRequestTrailersRequireBackendSupport(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodPost)
	stream := &trailerBackendStream{}
	conn.stream = stream
	req.Trailer = http.Header{"Content-Digest": {"digest"}}
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Code != http.StatusBadGateway || stream.requests != 0 {
		t.Fatalf("unsupported trailers: status=%d backend requests=%d", rec.Code, stream.requests)
	}
}
