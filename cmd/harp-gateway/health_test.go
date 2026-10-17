package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGatewayHealthStatus(t *testing.T) {
	for _, code := range []int{200, 204, 503} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
		got := probeGatewayHealth(context.Background(), srv.Client(), srv.URL)
		srv.Close()
		if got != (code < 300) {
			t.Fatalf("status %d health %v", code, got)
		}
	}
	if _, err := startGatewayHealth(context.Background(), "file:///etc/passwd"); err == nil {
		t.Fatal("non-HTTP health URL accepted")
	}
}
