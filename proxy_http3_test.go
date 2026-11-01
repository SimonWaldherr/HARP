package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"github.com/quic-go/quic-go/http3"
)

// Exercise the real HTTP/3 transport through the proxy handler and cache.
func TestHTTP3QueryCacheAndDigest(t *testing.T) {
	_, backend := setupCachedRequest(t, methodQuery)
	cacheStore.Clear()
	responseBody := []byte("query result")
	digestBytes := sha256.Sum256(responseBody)
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(digestBytes[:]) + ":"
	requestDigestBytes := sha256.Sum256([]byte("select *"))
	requestDigest := "sha-256=:" + base64.StdEncoding.EncodeToString(requestDigestBytes[:]) + ":"
	stream := &cachePathBackendStream{response: &pb.HTTPResponse{
		Status: 200, BodyBytes: responseBody,
		Headers: map[string]string{"Content-Digest": digest},
	}}
	backend.stream = stream

	// Trust httptest's certificate instead of disabling verification.
	certServer := httptest.NewTLSServer(http.NotFoundHandler())
	defer certServer.Close()
	cert := certServer.TLS.Certificates[0]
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
	server := &http3.Server{Handler: http.HandlerFunc(httpHandler), TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(packet) }()
	defer func() {
		server.Close()
		packet.Close()
		<-serverDone
	}()
	transport := &http3.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer transport.Close()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	for i := 0; i < 2; i++ {
		req, err := http.NewRequest(methodQuery, "https://"+packet.LocalAddr().String()+"/cached", bytes.NewBufferString("select *"))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "example.com"
		req.SetBasicAuth("user", "secret")
		req.Header.Set("Content-Type", "application/sql")
		req.Header.Set("Content-Digest", requestDigest)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.ProtoMajor != 3 || resp.StatusCode != 200 || !bytes.Equal(body, responseBody) || resp.Header.Get("Content-Digest") != digest {
			t.Fatalf("HTTP/3 response: proto=%s status=%d body=%q digest=%q err=%v", resp.Proto, resp.StatusCode, body, resp.Header.Get("Content-Digest"), err)
		}
	}
	if stream.request == nil || stream.request.Method != methodQuery || string(stream.request.BodyBytes) != "select *" || pb.HTTPHeaderFromProto(stream.request.Headers, stream.request.HeaderValues).Get("Content-Digest") != requestDigest || metrics.CacheHits.Value() != 1 {
		t.Fatalf("QUERY forwarding or cache failed: request=%v hits=%d", stream.request, metrics.CacheHits.Value())
	}
}
