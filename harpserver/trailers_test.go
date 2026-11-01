package harpserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	pb "github.com/SimonWaldherr/HARP/harp"
)

func TestResponseHeadersAndTrailers(t *testing.T) {
	header := http.Header{
		"Trailer":                             {"Content-Digest, X-Result"},
		"Content-Digest":                      {"sha-256=:abc=:"},
		"X-Result":                            {"one", "two"},
		http.TrailerPrefix + "X-Late":         {"late"},
		http.TrailerPrefix + "Content-Length": {"1"},
	}
	headers, trailers := responseHeadersAndTrailers(header)
	if headers.Get("Content-Digest") != "" || headers.Get("X-Result") != "" || trailers.Get("Content-Digest") != "sha-256=:abc=:" || len(trailers.Values("X-Result")) != 2 || trailers.Get("X-Late") != "late" || trailers.Get("Content-Length") != "" {
		t.Fatalf("headers=%v trailers=%v", headers, trailers)
	}
}

func TestBufferedResponseHeaders(t *testing.T) {
	header := http.Header{"Content-Type": {"text/plain"}}
	headers, trailers := bufferedResponseHeaders(header)
	if headers.Get("Content-Type") != "text/plain" || len(trailers) != 0 {
		t.Fatalf("headers=%v trailers=%v", headers, trailers)
	}
	header[http.TrailerPrefix+"X-Checksum"] = []string{"sum"}
	headers, trailers = bufferedResponseHeaders(header)
	if headers.Get(http.TrailerPrefix+"X-Checksum") != "" || trailers.Get("X-Checksum") != "sum" {
		t.Fatalf("headers=%v trailers=%v", headers, trailers)
	}
}

func TestRequestTrailersFromProto(t *testing.T) {
	req, err := convertProtoToHTTPRequest(&pb.HTTPRequest{Method: "POST", Url: "/", Trailers: []*pb.HTTPHeader{{Name: "Content-Digest", Values: []string{"digest"}}}})
	if err != nil || req.Trailer.Get("Content-Digest") != "digest" {
		t.Fatalf("request=%v error=%v", req, err)
	}
}

func TestRequestTrailersReachHTTPUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "body" || r.Trailer.Get("Content-Digest") != "digest" {
			t.Errorf("body=%q trailer=%v error=%v", body, r.Trailer, err)
		}
	}))
	defer upstream.Close()
	req, err := convertProtoToHTTPRequest(&pb.HTTPRequest{Method: "POST", Url: upstream.URL, BodyBytes: []byte("body"), Trailers: []*pb.HTTPHeader{{Name: "Content-Digest", Values: []string{"digest"}}}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestStreamingWriterSendsTrailersAtEnd(t *testing.T) {
	var final http.Header
	writer := newStreamingResponseWriter(func(_ int, headers, trailers http.Header, body []byte, end bool) error {
		if !end && trailers != nil {
			t.Error("trailers sent before end")
		}
		if end {
			final = trailers
		}
		return nil
	})
	writer.Header().Add("Trailer", "Content-Digest")
	_, _ = writer.Write([]byte("body"))
	writer.Header().Set("Content-Digest", "digest")
	if err := writer.Close(); err != nil || final.Get("Content-Digest") != "digest" {
		t.Fatalf("trailers=%v error=%v", final, err)
	}
}
