package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"github.com/SimonWaldherr/HARP/harpserver"
	"github.com/quic-go/quic-go/http3"
	"google.golang.org/grpc"
)

func TestStreamingUploadAcrossBridge(t *testing.T) {
	isolateServiceRegistry(t)
	oldConfig, oldMetrics, oldRules, oldLimiter, oldSem := config, metrics, allowedRegistrationRules, rateLimiter, requestSem
	config = Config{EnableStreamingUploads: true, MaxRequestBodySize: 1 << 20, AllowedRegistration: []AllowedRegistrationRule{{Route: "/.*", Key: "key"}}}
	metrics, allowedRegistrationRules, rateLimiter, requestSem = newTestMetrics(), nil, NewRateLimiter(100), nil
	t.Cleanup(func() {
		config, metrics, allowedRegistrationRules, rateLimiter, requestSem = oldConfig, oldMetrics, oldRules, oldLimiter, oldSem
	})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.WaitForHandlers(true))
	pb.RegisterHarpServiceServer(server, &harpService{})
	go server.Serve(lis)
	defer func() { server.Stop(); lis.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payload := bytes.Repeat([]byte("payload"), 12000)
	got := make(chan []byte, 1)
	started := make(chan struct{}, 1)
	readErrors := make(chan error, 1)
	trailers := make(chan http.Header, 1)
	backend := &harpserver.BackendServer{ProxyURL: lis.Addr().String(), Name: "upload", Domain: "example.com", Route: "/upload", Key: "key", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		if strings.HasSuffix(r.URL.Path, "/early") {
			_, _ = io.WriteString(w, "early")
			return
		}
		body, err := io.ReadAll(r.Body)
		readErrors <- err
		trailers <- r.Trailer.Clone()
		got <- body
		_, _ = io.WriteString(w, "ok")
	})}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = backend.ListenAndServeHarpContext(ctx) }()
	defer func() { cancel(); wg.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if conn, _, _ := matchBackend("example.com", "/upload"); conn != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("backend did not register")
		}
		time.Sleep(time.Millisecond * 10)
	}
	front := httptest.NewServer(http.HandlerFunc(httpHandler))
	defer front.Close()
	req, err := http.NewRequest(http.MethodPost, front.URL+"/upload", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	responseBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(responseBody) != "ok" {
		t.Fatalf("response %d %q", resp.StatusCode, responseBody)
	}
	if body := <-got; !bytes.Equal(body, payload) {
		t.Fatalf("received %d bytes, want %d", len(body), len(payload))
	}
	if err := <-readErrors; err != nil {
		t.Fatalf("backend read: %v", err)
	}
	<-trailers
	<-started
	reader, writer := io.Pipe()
	streamReq, err := http.NewRequest(http.MethodPost, front.URL+"/upload", reader)
	if err != nil {
		t.Fatal(err)
	}
	streamReq.Host = "example.com"
	completed := make(chan error, 1)
	go func() {
		response, err := front.Client().Do(streamReq)
		if err == nil {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			if response.StatusCode != 200 {
				err = fmt.Errorf("status %d", response.StatusCode)
			}
		}
		completed <- err
	}()
	firstDone := make(chan struct{})
	go func() { _, _ = writer.Write([]byte("first")); close(firstDone) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("backend did not start before upload completed")
	}
	<-firstDone
	_, _ = writer.Write([]byte("second"))
	writer.Close()
	if err := <-completed; err != nil {
		t.Fatal(err)
	}
	if body := <-got; string(body) != "firstsecond" {
		t.Fatalf("streamed body %q", body)
	}
	if err := <-readErrors; err != nil {
		t.Fatalf("backend read: %v", err)
	}
	<-trailers
	trailerReq, err := http.NewRequest(http.MethodPost, front.URL+"/upload", io.NopCloser(strings.NewReader("with-trailer")))
	if err != nil {
		t.Fatal(err)
	}
	trailerReq.Host = "example.com"
	trailerReq.ContentLength = -1
	trailerReq.Trailer = http.Header{"Content-Digest": {"digest"}}
	trailerResp, err := front.Client().Do(trailerReq)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, trailerResp.Body)
	trailerResp.Body.Close()
	if trailerResp.StatusCode != 200 {
		t.Fatalf("trailer upload status %d", trailerResp.StatusCode)
	}
	<-started
	if body := <-got; string(body) != "with-trailer" {
		t.Fatalf("trailer body %q", body)
	}
	if err := <-readErrors; err != nil {
		t.Fatal(err)
	}
	if got := <-trailers; got.Get("Content-Digest") != "digest" {
		t.Fatalf("missing upload trailer: %v", got)
	}
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, err = io.WriteString(conn, "POST /upload/early HTTP/1.1\r\nHost: example.com\r\nTransfer-Encoding: chunked\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("early response to stalled client: %v", err)
	}
	earlyBody, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || string(earlyBody) != "early" {
		t.Fatalf("early response %d %q: %v", response.StatusCode, earlyBody, err)
	}
	<-started
	config.MaxRequestBodySize = 32 << 10
	oversized, err := http.NewRequest(http.MethodPost, front.URL+"/upload", io.NopCloser(bytes.NewReader(payload)))
	if err != nil {
		t.Fatal(err)
	}
	oversized.Host = "example.com"
	oversized.ContentLength = -1
	limited, err := front.Client().Do(oversized)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, limited.Body)
	limited.Body.Close()
	if limited.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized response %d", limited.StatusCode)
	}
	<-started
	<-got
	if err := <-readErrors; err == nil {
		t.Fatal("backend did not observe truncated upload")
	}
	<-trailers
	h2 := httptest.NewUnstartedServer(http.HandlerFunc(httpHandler))
	h2.EnableHTTP2 = true
	h2.StartTLS()
	defer h2.Close()
	testEarlyUploadResponse(t, h2.Client(), h2.URL, 2)
	<-started
	cert := h2.TLS.Certificates[0]
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	packet, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h3 := &http3.Server{Handler: http.HandlerFunc(httpHandler), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}}
	done := make(chan error, 1)
	go func() { done <- h3.Serve(packet) }()
	defer func() { h3.Close(); packet.Close(); <-done }()
	transport := &http3.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer transport.Close()
	testEarlyUploadResponse(t, &http.Client{Transport: transport, Timeout: 3 * time.Second}, "https://"+packet.LocalAddr().String(), 3)
	<-started
}

func testEarlyUploadResponse(t *testing.T, client *http.Client, base string, major int) {
	t.Helper()
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequest(http.MethodPost, base+"/upload/early", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	response, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP/%d early upload: %v", major, err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.ProtoMajor != major || response.StatusCode != 200 || string(body) != "early" {
		t.Fatalf("HTTP/%d early response: proto=%s status=%d body=%q error=%v", major, response.Proto, response.StatusCode, body, err)
	}
}

func TestStreamingUploadFallsBackWithoutReadDeadline(t *testing.T) {
	req, conn := setupCachedRequest(t, http.MethodPost)
	config.EnableStreamingUploads = true
	conn.supportsStreamingUploads = true
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: 200}}
	conn.stream = stream
	req.Body = io.NopCloser(strings.NewReader("buffered"))
	req.ContentLength = int64(len("buffered"))
	rec := httptest.NewRecorder()
	httpHandler(rec, req)
	if rec.Code != 200 || stream.request == nil || stream.request.StreamingBody || string(stream.request.BodyBytes) != "buffered" {
		t.Fatalf("buffered fallback: status=%d request=%v", rec.Code, stream.request)
	}
}

func TestStreamingUploadFallsBackForLegacyBackend(t *testing.T) {
	_, conn := setupCachedRequest(t, http.MethodPost)
	config.EnableStreamingUploads = true
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{Status: 200}}
	conn.stream = stream
	front := httptest.NewServer(http.HandlerFunc(httpHandler))
	defer front.Close()
	req, err := http.NewRequest(http.MethodPost, front.URL+"/cached", strings.NewReader("legacy"))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	req.SetBasicAuth("user", "secret")
	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || stream.request == nil || stream.request.StreamingBody || string(stream.request.BodyBytes) != "legacy" {
		t.Fatalf("legacy fallback: status=%d request=%v", resp.StatusCode, stream.request)
	}
}
