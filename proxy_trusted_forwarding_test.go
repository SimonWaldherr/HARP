package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func trustForwardingPeerForTest(t *testing.T, cidr string) {
	t.Helper()
	old := trustedProxyPrefixes
	prefixes, err := compileAddressPrefixes("trustedProxyCIDRs", []string{cidr})
	if err != nil {
		t.Fatal(err)
	}
	trustedProxyPrefixes = prefixes
	t.Cleanup(func() { trustedProxyPrefixes = old })
}

func TestForwardingTrustBoundary(t *testing.T) {
	trustForwardingPeerForTest(t, "192.0.2.0/24")
	for _, tc := range []struct {
		name, remote, host, proto, wantFor string
	}{
		{"untrusted", "203.0.113.5:3456", "public.example", "http", "203.0.113.5"},
		{"trusted", "192.0.2.2:3456", "edge.example", "https", "spoofed"},
		{"mapped trusted", "[::ffff:192.0.2.2]:3456", "edge.example", "https", "spoofed"},
		{"invalid peer", "invalid", "public.example", "http", "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://public.example/path", nil)
			req.RemoteAddr = tc.remote
			req.Header.Set("X-Forwarded-For", "spoofed")
			req.Header.Set("X-Forwarded-Host", "edge.example")
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("X-Forwarded-Client-Cert", "spoofed")
			req.Header["x-FORWARDED-custom"] = []string{"spoofed"}
			req.Header.Set("X-Real-IP", "spoofed")
			req.Header.Set("Forwarded", "for=spoofed")
			for _, headers := range []http.Header{forwardedRequestHeaders(req), websocketForwardedRequestHeaders(req)} {
				if headers.Get("X-Forwarded-Host") != tc.host || headers.Get("X-Forwarded-Proto") != tc.proto || headers.Get("X-Forwarded-For") != tc.wantFor {
					t.Fatalf("unexpected forwarded headers: %v", headers)
				}
				if tc.host == "public.example" && (headers.Get("X-Real-IP") != "" || headers.Get("X-Forwarded-Client-Cert") != "" || headers.Get("X-Forwarded-Custom") != "" || strings.Contains(headers.Get("Forwarded"), "spoofed")) {
					t.Fatalf("untrusted metadata retained: %v", headers)
				}
			}
		})
	}
}

func TestTrustedProxyCIDRValidation(t *testing.T) {
	if err := validateConfig(Config{TrustedProxyCIDRs: []string{"not-a-network"}}); err == nil || !strings.Contains(err.Error(), "trustedProxyCIDRs") {
		t.Fatalf("invalid trusted proxy CIDR accepted: %v", err)
	}
}
