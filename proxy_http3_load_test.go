package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"github.com/quic-go/quic-go/http3"
)

type http3LoadBackend struct{ pb.HarpService_ProxyServer }

func (*http3LoadBackend) Send(msg *pb.ServerMessage) error {
	req := msg.GetHttpRequest()
	pending, ok := pendingResponses.Get(req.RequestId)
	if !ok {
		return fmt.Errorf("response no longer pending")
	}
	pending.ch <- &pb.HTTPResponse{Status: http.StatusOK, BodyBytes: bytes.Clone(req.BodyBytes)}
	return nil
}

func TestHTTP3ConcurrentQueries(t *testing.T) {
	_, backend := setupCachedRequest(t, methodQuery)
	config.EnableCache = false
	rateLimiter = NewRateLimiter(10000)
	backend.stream = &http3LoadBackend{}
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
	defer func() { server.Close(); packet.Close(); <-serverDone }()
	transport := &http3.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}}
	defer transport.Close()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	const requests = 128
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := []byte(fmt.Sprintf("query-%d", i))
			req, err := http.NewRequest(methodQuery, "https://"+packet.LocalAddr().String()+"/cached", bytes.NewReader(body))
			if err != nil {
				t.Error(err)
				return
			}
			req.Host = "example.com"
			req.SetBasicAuth("user", "secret")
			<-start
			resp, err := client.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if err != nil || resp.ProtoMajor != 3 || resp.StatusCode != 200 || !bytes.Equal(body, got) {
				t.Errorf("query %d: protocol %s status %d body %q error %v", i, resp.Proto, resp.StatusCode, got, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if metrics.InflightRequests.Value() != 0 || backend.inflight.Load() != 0 {
		t.Error("concurrent requests leaked backend reservations")
	}
}
