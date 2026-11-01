package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/http2"
)

// newServiceHandler validates configuration before registration. ReverseProxy
// preserves binary bodies, repeated headers, redirects, and WebSocket upgrades.
func newServiceHandler(svc ServiceConfig, shared *http.Transport) (http.Handler, error) {
	if svc.Name == "" || !strings.HasPrefix(svc.Route, "/") || strings.ContainsAny(svc.Route, "?#") {
		return nil, fmt.Errorf("name and an absolute route path are required")
	}
	if svc.TimeoutSeconds < 0 {
		return nil, fmt.Errorf("timeoutSeconds must not be negative")
	}
	if _, ok := pb.ParseStreamType(svc.StreamingType); !ok {
		return nil, fmt.Errorf("unsupported streamingType %q", svc.StreamingType)
	}
	target, err := url.Parse(svc.Upstream)
	if err != nil || target.Hostname() == "" || target.User != nil || target.Fragment != "" || target.Opaque != "" {
		return nil, fmt.Errorf("upstream must be an absolute URL without credentials or a fragment")
	}
	var transport http.RoundTripper = shared
	switch target.Scheme {
	case "http", "https":
	case "ws":
		target.Scheme = "http"
	case "wss":
		target.Scheme = "https"
	case "h2c":
		target.Scheme = "http"
		dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		transport = &http2.Transport{
			AllowHTTP:          true,
			DisableCompression: true,
			DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
				return dialer.DialContext(ctx, network, addr)
			},
		}
	default:
		return nil, fmt.Errorf("unsupported upstream scheme %q (use http, https, ws, wss, or h2c)", target.Scheme)
	}
	if svc.UnixSocket != "" {
		if !filepath.IsAbs(svc.UnixSocket) || (strings.HasPrefix(svc.Upstream, "h2c:") || target.Scheme != "http") {
			return nil, fmt.Errorf("unixSocket requires an absolute socket path and an http or ws upstream")
		}
		local := shared.Clone()
		local.Proxy = nil
		dialer := &net.Dialer{Timeout: 10 * time.Second}
		local.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", svc.UnixSocket)
		}
		transport = local
	}
	if svc.UpstreamHost != "" && !httpguts.ValidHostHeader(svc.UpstreamHost) {
		return nil, fmt.Errorf("invalid upstreamHost")
	}
	for name, value := range svc.AddHeaders {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return nil, fmt.Errorf("invalid addHeaders entry %q", name)
		}
		if strings.EqualFold(name, "Host") && !httpguts.ValidHostHeader(value) {
			return nil, fmt.Errorf("invalid Host in addHeaders")
		}
	}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			if svc.StripPrefix {
				prefix := strings.TrimSuffix(svc.Route, "/")
				// Trim the decoded prefix while retaining escaped path separators.
				raw := pr.Out.URL.EscapedPath()
				cut := 0
				for decoded := 0; decoded < len(prefix) && cut < len(raw); decoded++ {
					if raw[cut] == '%' {
						cut += 3
					} else {
						cut++
					}
				}
				pr.Out.URL.Path = strings.TrimPrefix(pr.Out.URL.Path, prefix)
				pr.Out.URL.RawPath = raw[cut:]
			}
			pr.SetURL(target)
			// The public HARP proxy has already constructed these headers.
			for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port"} {
				if values := pr.In.Header.Values(name); len(values) > 0 {
					pr.Out.Header[name] = append([]string(nil), values...)
				}
			}
			if svc.UpstreamHost != "" {
				pr.Out.Host = svc.UpstreamHost
			}
			for name, value := range svc.AddHeaders {
				if strings.EqualFold(name, "Host") {
					pr.Out.Host = value
				} else {
					pr.Out.Header.Set(name, value)
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			span := trace.SpanFromContext(resp.Request.Context())
			span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
			if resp.StatusCode >= 400 {
				span.SetStatus(codes.Error, "upstream response error")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			trace.SpanFromContext(r.Context()).SetStatus(codes.Error, "upstream request failed")
			log.Printf("[%s] Upstream request failed: %v", svc.Name, err)
			http.Error(w, "upstream request failed", http.StatusBadGateway)
		},
	}
	if svc.Streaming || svc.StreamingType != "" {
		proxy.FlushInterval = -1
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := strings.TrimSuffix(svc.Route, "/")
		if r.URL.Path != prefix && !strings.HasPrefix(r.URL.Path, prefix+"/") {
			http.NotFound(w, r)
			return
		}
		// net/http normally catches this sentinel. HARP invokes handlers directly.
		defer func() {
			if v := recover(); v != nil && v != http.ErrAbortHandler {
				panic(v)
			}
		}()
		timeout := time.Duration(svc.TimeoutSeconds) * time.Second
		if timeout == 0 && !svc.Streaming && svc.StreamingType == "" && !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			timeout = 30 * time.Second
		}
		if timeout > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			r = r.WithContext(ctx)
		}
		ctx, span := otel.Tracer("github.com/SimonWaldherr/HARP/gateway").Start(r.Context(), "HTTP "+r.Method, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attribute.String("http.request.method", r.Method)))
		defer span.End()
		r = r.Clone(ctx)
		if span.SpanContext().IsValid() {
			propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(r.Header))
		}
		proxy.ServeHTTP(w, r)
	}), nil
}
