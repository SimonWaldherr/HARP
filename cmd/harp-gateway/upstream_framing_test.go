package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestHTTP2ToHTTP1PreservesRequestBoundaries(t *testing.T) {
	var mu sync.Mutex
	var received []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		mu.Lock()
		received = append(received, fmt.Sprintf("%d %s %s", r.ProtoMajor, r.URL.Path, body))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	gateway := gatewayHandler(t, ServiceConfig{Name: "framing", Route: "/", Upstream: upstream.URL})
	front := httptest.NewUnstartedServer(gateway)
	front.EnableHTTP2 = true
	front.StartTLS()
	defer front.Close()
	client := front.Client()
	for _, tc := range []struct{ path, body string }{
		{"/first", "data\r\n\r\nGET /injected HTTP/1.1\r\nHost: local\r\n\r\n"},
		{"/second", "next"},
	} {
		resp, err := client.Post(front.URL+tc.path, "text/plain", strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusNoContent {
			t.Fatalf("response %s %d", resp.Proto, resp.StatusCode)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 || received[0] != "1 /first data\r\n\r\nGET /injected HTTP/1.1\r\nHost: local\r\n\r\n" || received[1] != "1 /second next" {
		t.Fatalf("upstream request boundaries changed: %q", received)
	}
}
