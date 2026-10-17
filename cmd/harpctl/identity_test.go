package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestKeygenAndIdentityCLI(t *testing.T) {
	file := filepath.Join(t.TempDir(), "node.pem")
	var out, stderr bytes.Buffer
	if code := run([]string{"keygen", "-out", file, "-node-id", "home"}, &out, &stderr); code != exitOK {
		t.Fatalf("keygen: %s", stderr.String())
	}
	var node map[string]any
	if err := json.Unmarshal(out.Bytes(), &node); err != nil || node["id"] != "home" {
		t.Fatalf("public node: %s", out.String())
	}
	out.Reset()
	if code := run([]string{"identity", "-key", file, "-node-id", "home"}, &out, &stderr); code != exitOK {
		t.Fatal(stderr.String())
	}
	if code := run([]string{"keygen", "-out", file}, &out, &stderr); code != exitFailure {
		t.Fatal("overwrote key")
	}
}

func TestStatusCLIAuth(t *testing.T) {
	t.Setenv("HARP_ADMIN_PASSWORD", "test-password")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "operator" || password != "test-password" || r.URL.Path != "/ops/api/status" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"nodes":[]}`))
	}))
	defer srv.Close()
	var out, stderr bytes.Buffer
	if code := run([]string{"status", "-addr", srv.URL, "-admin-path", "/ops", "-username", "operator"}, &out, &stderr); code != exitOK {
		t.Fatalf("status %d: %s", code, stderr.String())
	}
}
