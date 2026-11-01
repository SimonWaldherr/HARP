// cmd/harp-gateway/main.go
// harp-gateway is a standalone agent that reads a JSON configuration file and
// exposes local HTTP services through a remote HARP proxy. Install it on a
// Raspberry Pi or home server and describe your services in a config file —
// no Go code required.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/SimonWaldherr/HARP/harpserver"
	"github.com/SimonWaldherr/HARP/internal/telemetry"
)

// GatewayConfig is the top-level configuration for the gateway agent.
type GatewayConfig struct {
	Workers        *harpserver.WorkerOptions       `json:"workers"`
	HealthCheckURL string                          `json:"healthCheckURL"`
	Registration   *harpserver.RegistrationOptions `json:"registration"`
	ProxyURLs      []string                        `json:"proxyURLs"`
	Identity       *harpserver.IdentityOptions     `json:"identity"`
	TLS            *harpserver.TLSOptions          `json:"tls"`
	// Name identifies this gateway on the HARP proxy.
	Name string `json:"name"`
	// ProxyURL is the gRPC address of the HARP proxy, e.g. "proxy.example.com:50054".
	ProxyURL string `json:"proxyURL"`
	// Key is the authentication key for route registration.
	Key string `json:"key"`
	// Domain is the regex matched against incoming request domains (default ".*").
	Domain string `json:"domain"`
	// ReconnectInterval is the initial delay for jittered exponential reconnects (default "5s").
	ReconnectInterval string `json:"reconnectInterval"`
	// Services lists the local services to expose.
	Services []ServiceConfig `json:"services"`
	// UpstreamMaxIdleConns sets Transport.MaxIdleConns (default 200).
	UpstreamMaxIdleConns int `json:"upstreamMaxIdleConns"`
	// UpstreamMaxIdleConnsPerHost sets Transport.MaxIdleConnsPerHost (default 100).
	UpstreamMaxIdleConnsPerHost int `json:"upstreamMaxIdleConnsPerHost"`
	// UpstreamMaxConnsPerHost sets Transport.MaxConnsPerHost (default 0 = unlimited).
	UpstreamMaxConnsPerHost int `json:"upstreamMaxConnsPerHost"`
}

// ServiceConfig describes a single local service to expose via HARP.
type ServiceConfig struct {
	// Name is a human-readable label for this service.
	Name string `json:"name"`
	// Route is the public URL path prefix registered with the proxy (e.g. "/homeassistant/").
	Route string `json:"route"`
	// Upstream is the local HTTP base URL to forward requests to (e.g. "http://localhost:8123").
	Upstream string `json:"upstream"`
	// StripPrefix removes the route prefix before forwarding to the upstream.
	// For example, with route="/ha/" and stripPrefix=true, a request to /ha/api/states
	// is forwarded to http://upstream/api/states.
	StripPrefix bool `json:"stripPrefix"`
	// AddHeaders are extra headers added to every request forwarded to the upstream.
	AddHeaders map[string]string `json:"addHeaders"`
	// TimeoutSeconds is the per-request timeout for the upstream call.
	// Non-streaming routes default to 30 seconds. Streaming routes use no
	// timeout when this is 0, which is useful for long-running live generation.
	TimeoutSeconds int `json:"timeoutSeconds"`
	// Streaming enables chunked forwarding for long-lived responses (SSE/token streams).
	Streaming bool `json:"streaming"`
	// StreamingType selects a harp stream preset or supported MIME type.
	StreamingType string `json:"streamingType"`
	// UnixSocket connects to an HTTP upstream over an absolute Unix socket path.
	UnixSocket string `json:"unixSocket"`
	// UpstreamHost overrides the HTTP Host header for upstream virtual hosts.
	UpstreamHost string `json:"upstreamHost"`
}

func main() {
	configPath := flag.String("config", "gateway.json", "Path to gateway configuration file")
	flag.Parse()
	shutdownTracing, err := telemetry.Setup(context.Background(), "harp-gateway")
	if err != nil {
		log.Fatalf("Configure tracing: %v", err)
	}

	data, err := os.ReadFile(*configPath)
	if err != nil {
		log.Fatalf("Failed to read config file %q: %v", *configPath, err)
	}

	var cfg GatewayConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatalf("Failed to parse config: %v", err)
	}

	if cfg.Name == "" {
		cfg.Name = "harp-gateway"
	}
	if cfg.Domain == "" {
		cfg.Domain = ".*"
	}
	if len(cfg.Services) == 0 {
		log.Fatal("No services defined in config")
	}

	reconnect := 5 * time.Second
	if cfg.ReconnectInterval != "" {
		d, err := time.ParseDuration(cfg.ReconnectInterval)
		if err != nil || d <= 0 {
			log.Fatal("reconnectInterval must be a positive Go duration")
		}
		reconnect = d
	}

	helper := &harpserver.BackendServer{
		Workers:           cfg.Workers,
		Registration:      cfg.Registration,
		ProxyURLs:         cfg.ProxyURLs,
		Identity:          cfg.Identity,
		TLS:               cfg.TLS,
		Name:              cfg.Name,
		ProxyURL:          cfg.ProxyURL,
		Key:               cfg.Key,
		Domain:            cfg.Domain,
		ReconnectInterval: reconnect,
	}
	if cfg.HealthCheckURL != "" {
		if helper.Registration == nil {
			log.Fatal("healthCheckURL requires registration options")
		}
		ready, err := startGatewayHealth(context.Background(), cfg.HealthCheckURL)
		if err != nil {
			log.Fatal(err)
		}
		helper.Registration.State = func() harpserver.EndpointState {
			return harpserver.EndpointState{Ready: ready.Load() && !helper.Registration.InitiallyUnready}
		}
	}

	transport := newUpstreamTransport(cfg)
	defer transport.CloseIdleConnections()
	seenRoutes := make(map[string]bool)
	for _, svc := range cfg.Services {
		if seenRoutes[svc.Route] {
			log.Fatalf("Duplicate service route %q", svc.Route)
		}
		seenRoutes[svc.Route] = true
		handler, err := newServiceHandler(svc, transport)
		if err != nil {
			log.Fatalf("Invalid service %q: %v", svc.Name, err)
		}
		helper.Routes = append(helper.Routes, harpserver.RouteConfig{
			Name: svc.Name, Path: svc.Route, Handler: handler,
			Streaming: svc.Streaming || svc.StreamingType != "", StreamType: svc.StreamingType,
		})
		log.Printf("Registering service %q on %s", svc.Name, svc.Route)
	}

	log.Printf("harp-gateway %q connecting to %s with %d service(s)...", cfg.Name, cfg.ProxyURL, len(cfg.Services))
	err = helper.ListenAndServeHarp()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if shutdownErr := shutdownTracing(ctx); shutdownErr != nil {
		log.Printf("Trace shutdown: %v", shutdownErr)
	}
	cancel()
	if err != nil {
		log.Fatal(err)
	}
}

func newUpstreamTransport(cfg GatewayConfig) *http.Transport {
	maxIdleConns := cfg.UpstreamMaxIdleConns
	if maxIdleConns <= 0 {
		maxIdleConns = 200
	}
	maxIdleConnsPerHost := cfg.UpstreamMaxIdleConnsPerHost
	if maxIdleConnsPerHost <= 0 {
		maxIdleConnsPerHost = 100
	}
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		DialContext:           dialer.DialContext,
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          maxIdleConns,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		MaxConnsPerHost:       cfg.UpstreamMaxConnsPerHost,
		IdleConnTimeout:       90 * time.Second,
	}
}
