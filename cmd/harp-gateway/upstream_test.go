package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

func gatewayHandler(t *testing.T, svc ServiceConfig) http.Handler {
	t.Helper()
	transport := newUpstreamTransport(GatewayConfig{})
	t.Cleanup(transport.CloseIdleConnections)
	h, err := newServiceHandler(svc, transport)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestUpstreamFormatsAndMetadata(t *testing.T) {
	var upload bytes.Buffer
	multi := multipart.NewWriter(&upload)
	part, err := multi.CreateFormFile("file", "binary.bin")
	if err != nil {
		t.Fatal(err)
	}
	part.Write([]byte{0xff, 0, 0xfe})
	multi.Close()
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	gz.Write([]byte("compressed response"))
	gz.Close()
	for contentType, body := range map[string][]byte{
		"application/json":                  []byte(`{"hello":"world"}`),
		"application/xml":                   []byte(`<hello>world</hello>`),
		"text/csv":                          []byte("name,value\nhello,world\n"),
		"application/cbor":                  {0xa1, 0x61, 0x61, 0x01},
		"application/msgpack":               {0x81, 0xa1, 0x61, 0x01},
		"application/protobuf":              {0x0a, 0x02, 0xff, 0x00},
		"application/octet-stream":          {0xff, 0xfe, 0x00, 0x80},
		"application/x-www-form-urlencoded": []byte("name=hello+world"),
		multi.FormDataContentType():         upload.Bytes(),
		"application/gzip":                  compressed.Bytes(),
	} {
		t.Run(contentType, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI != "/base/a%2Fb?fixed=1&q=a%2Bb" {
					t.Errorf("URI changed: %s", r.RequestURI)
				}
				if r.Host != "internal.example" || r.Header.Get("X-Forwarded-Host") != "public.example" || len(r.Header.Values("X-Multi")) != 2 {
					t.Errorf("request metadata lost: %s %v", r.Host, r.Header)
				}
				if r.Header.Get("X-Hop") != "" {
					t.Error("hop-by-hop header forwarded")
				}
				w.Header().Set("Content-Type", r.Header.Get("Content-Type"))
				w.Header().Add("Set-Cookie", "a=1")
				w.Header().Add("Set-Cookie", "b=2")
				w.WriteHeader(http.StatusCreated)
				io.Copy(w, r.Body)
			}))
			defer upstream.Close()
			h := gatewayHandler(t, ServiceConfig{Name: "formats", Route: "/api/", Upstream: upstream.URL + "/base?fixed=1", StripPrefix: true, UpstreamHost: "internal.example"})
			r := httptest.NewRequest("POST", "http://public.example/api/a%2Fb?q=a%2Bb", bytes.NewReader(body))
			r.Header.Set("Content-Type", contentType)
			r.Header.Set("X-Forwarded-Host", "public.example")
			r.Header.Add("X-Multi", "one")
			r.Header.Add("X-Multi", "two")
			r.Header.Set("Connection", "X-Hop")
			r.Header.Set("X-Hop", "private")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 201 || !bytes.Equal(w.Body.Bytes(), body) || w.Header().Get("Content-Type") != contentType || len(w.Header().Values("Set-Cookie")) != 2 {
				t.Fatalf("response changed: %d %v %x", w.Code, w.Header(), w.Body.Bytes())
			}
		})
	}
}

func TestUpstreamRedirectNotFollowed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/start" {
			t.Error("gateway followed redirect")
		}
		http.Redirect(w, r, "/destination", http.StatusFound)
	}))
	defer upstream.Close()
	w := httptest.NewRecorder()
	gatewayHandler(t, ServiceConfig{Name: "redirect", Route: "/", Upstream: upstream.URL}).ServeHTTP(w, httptest.NewRequest("GET", "http://local/start", nil))
	if w.Code != 302 || w.Header().Get("Location") != "/destination" {
		t.Fatalf("redirect lost: %d %v", w.Code, w.Header())
	}
}

func TestUpstreamQuery(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "QUERY" || string(body) != "select *" || r.Header.Get("Content-Type") != "application/sql" {
			t.Errorf("QUERY changed: method=%q body=%q content-type=%q error=%v", r.Method, body, r.Header.Get("Content-Type"), err)
		}
		w.Header().Set("Accept-Query", "application/sql")
		io.WriteString(w, "result")
	}))
	defer upstream.Close()
	req := httptest.NewRequest("QUERY", "http://local/search", strings.NewReader("select *"))
	req.Header.Set("Content-Type", "application/sql")
	rec := httptest.NewRecorder()
	gatewayHandler(t, ServiceConfig{Name: "query", Route: "/", Upstream: upstream.URL}).ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "result" || rec.Header().Get("Accept-Query") != "application/sql" {
		t.Fatalf("QUERY response changed: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
}

func TestUpstreamH2C(t *testing.T) {
	upstream := httptest.NewServer(h2c.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("protocol = %s", r.Proto)
		}
		io.WriteString(w, "h2c works")
	}), &http2.Server{}))
	defer upstream.Close()
	w := httptest.NewRecorder()
	gatewayHandler(t, ServiceConfig{Name: "h2c", Route: "/", Upstream: strings.Replace(upstream.URL, "http:", "h2c:", 1)}).ServeHTTP(w, httptest.NewRequest("GET", "http://local/", nil))
	if w.Code != 200 || w.Body.String() != "h2c works" {
		t.Fatalf("h2c response: %d %s", w.Code, w.Body.String())
	}
}

func TestUpstreamUnixSocket(t *testing.T) {
	// Keep the pathname below macOS's Unix socket length limit.
	dir, err := os.MkdirTemp("/tmp", "harp-sock-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "http.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "unix works") })}
	defer server.Close()
	go server.Serve(listener)
	w := httptest.NewRecorder()
	gatewayHandler(t, ServiceConfig{Name: "unix", Route: "/", Upstream: "http://localhost", UnixSocket: socket}).ServeHTTP(w, httptest.NewRequest("GET", "http://local/", nil))
	if w.Code != 200 || w.Body.String() != "unix works" {
		t.Fatalf("unix response: %d %s", w.Code, w.Body.String())
	}
}

func TestUpstreamWebSocketUpgrade(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		rw.Flush()
		io.Copy(conn, rw)
	}))
	defer upstream.Close()
	gateway := httptest.NewServer(gatewayHandler(t, ServiceConfig{Name: "ws", Route: "/", Upstream: strings.Replace(upstream.URL, "http:", "ws:", 1)}))
	defer gateway.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(gateway.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: local\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 101 {
		t.Fatalf("upgrade status %d", resp.StatusCode)
	}
	payload := []byte{0x82, 0x03, 0xff, 0x00, 0xfe}
	conn.Write(payload)
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(reader, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("tunnel bytes changed: %x", got)
	}
}

func TestUpstreamConfigValidation(t *testing.T) {
	for _, svc := range []ServiceConfig{
		{Name: "bad", Route: "/", Upstream: "ftp://localhost"},
		{Name: "bad", Route: "/", Upstream: "http://user:secret@localhost"},
		{Name: "bad", Route: "relative", Upstream: "http://localhost"},
		{Name: "bad", Route: "/", Upstream: "http://localhost", StreamingType: "typo"},
		{Name: "bad", Route: "/", Upstream: "http://localhost", TimeoutSeconds: -1},
		{Name: "bad", Route: "/", Upstream: "http://localhost", UnixSocket: "relative.sock"},
		{Name: "bad", Route: "/", Upstream: "https://localhost", UnixSocket: "/tmp/test.sock"},
		{Name: "bad", Route: "/", Upstream: "http://localhost", AddHeaders: map[string]string{"X-Bad": "a\r\nb"}},
	} {
		if _, err := newServiceHandler(svc, newUpstreamTransport(GatewayConfig{})); err == nil {
			t.Errorf("invalid config accepted: %+v", svc)
		}
	}
}

func TestUpstreamContentEncodingPreserved(t *testing.T) {
	var payload bytes.Buffer
	z := gzip.NewWriter(&payload)
	z.Write([]byte("compressed XML"))
	z.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "application/xml")
		w.Write(payload.Bytes())
	}))
	defer upstream.Close()
	w := httptest.NewRecorder()
	gatewayHandler(t, ServiceConfig{Name: "gzip", Route: "/", Upstream: upstream.URL}).ServeHTTP(w, httptest.NewRequest("GET", "http://local/", nil))
	if w.Header().Get("Content-Encoding") != "gzip" || !bytes.Equal(w.Body.Bytes(), payload.Bytes()) {
		t.Fatal("upstream compression was changed")
	}
}

func TestGatewayInterfaceExample(t *testing.T) {
	data, err := os.ReadFile("gateway-interfaces.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg GatewayConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, svc := range cfg.Services {
		gatewayHandler(t, svc)
	}
}
