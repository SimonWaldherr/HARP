# HARP – HTTP Autoregister Reverse Proxy (gRPC Edition)

[![Go Report Card](https://goreportcard.com/badge/github.com/SimonWaldherr/HARP)](https://goreportcard.com/report/github.com/SimonWaldherr/HARP)
[![Build](https://github.com/SimonWaldherr/HARP/actions/workflows/go.yml/badge.svg?branch=main)](https://github.com/SimonWaldherr/HARP/actions/workflows/go.yml)
[![License: GPL](https://img.shields.io/badge/license-GPL-blue.svg)](./LICENSE)

HARP is a dynamic reverse proxy designed to expose backend applications (even those hidden behind NAT or firewalls) to the Internet without directly exposing them. Backends connect via gRPC, register their HTTP endpoints, and receive forwarded HTTP requests. The proxy supports per‑route authentication, caching, rate limiting, CORS, graceful shutdown, and includes helpers to easily wrap existing web‑applications.

For **private-to-private TCP access**, the optional [`harp-tunnel` agent](docs/PRIVATE_TUNNELS.md)
connects two systems behind NAT through a public HARP relay, without creating a
public HTTP route. It supports SSH, HTTPS, and other TCP services, separate
publish/connect permissions, optional Ed25519 identities, and load balancing.

---

## Why HARP?

Exposing a service on the Internet traditionally requires a public IP address, open firewall ports, DNS configuration, and TLS certificates — all before a single request is served. For devices behind NAT (home servers, Raspberry Pis, IoT gateways) or ephemeral developer machines, this is impractical or impossible.

HARP flips the model: **the backend initiates the connection outward** to a publicly hosted proxy. No inbound ports, no port forwarding, no VPN tunnels. The proxy accepts regular HTTP traffic from clients and shuttles it to the correct backend over a persistent gRPC stream. This means:

- **A Raspberry Pi behind a home router** can serve a public website without touching the router config.
- **A corporate laptop** can expose a local dev server to external testers with zero infrastructure changes.
- **IoT devices and home automation hubs** (Home Assistant, sensor networks) become reachable from anywhere, authenticated and rate‑limited at the proxy layer.
- **Microservices in restricted networks** can register and deregister routes dynamically, turning the proxy into a self‑updating service mesh entry point.

Unlike traditional reverse proxies (nginx, HAProxy, Traefik) that require the backend to be network‑reachable from the proxy, HARP works in the opposite direction. Unlike tunneling tools (ngrok, Cloudflare Tunnel) it is fully self‑hosted, open source, and gives you complete control over routing, authentication, caching, and observability — all in a single, dependency‑free Go binary.

---

## Table of Contents

- [Overview](#overview)
- [Features](#features)
- [Architecture](#architecture)
- [How It Works](#how-it-works)
- [Sequence Diagram](#sequence-diagram)
- [Installation & Usage](#installation--usage)
- [Configuration](#configuration)
- [Makefile](#makefile)
- [Examples](#examples)
- [Production & Deployment](#production--deployment)
- [Using the Web Handler Wrapper](#using-the-web-handler-wrapper)
- [HARP Gateway Agent](#harp-gateway-agent)
- [Integration Guide](./INTEGRATION.md)
- [License](#license)

---

## Overview

HARP allows your internal servers (or devices like Raspberry Pis) to securely expose HTTP endpoints by connecting to a publicly hosted proxy. The backends register via gRPC using a per‑route authentication mechanism defined in the configuration. Existing web‑applications can be integrated easily using the provided handler wrapper.

---

## Features

- **Per-route authentication** with regex matching and secret keys
- **Optional Ed25519 node identities** with challenge-response, tags, publication grants, one-time enrollment and live revocation — see [Identity and relay failover](docs/IDENTITY.md)
- **Verified gRPC TLS/mTLS and optional fallback relays**, preserving shared-key clients and configurations
- **In-memory and disk-based caching** with configurable TTL; the bounded memory cache evicts the earliest-expiring entry — see [Caching](docs/PRODUCTION.md#caching)
- **HEAD-aware caching** — HEAD reuses cached GET metadata without transferring the response body
- **Rate limiting** per client IP with automatic memory cleanup
- **Request body size limits** with early rejection for known oversized POST/PUT/PATCH payloads
- **Optional SDK worker pools** with bounded queues and HTTP 503 overload responses — see [Workers and response pools](docs/WORKERS_AND_POOLS.md)
- **CORS support** with lightweight local OPTIONS preflight handling
- **X-Request-ID tracing** — every proxied response includes a unique request ID header
- **Round-robin load balancing** across multiple backends registered for the same route
- **Optional versioned service leases** with readiness, drain mode, replica limits and weighted load balancing — see [Services](docs/SERVICES.md)
- **Per-route metrics** — track request counts per route via `/metrics`
- **Graceful shutdown** — drains connections on SIGINT/SIGTERM
- **Health check endpoint** at `/health` with uptime and backend count
- **Prometheus-style metrics** and pprof profiling endpoints
- **HTTP, HTTPS, and HTTP/3** support
- **Gateway upstreams:** HTTP(S), WebSockets (`ws`/`wss`), cleartext HTTP/2 (`h2c`), and HTTP over Unix sockets
- **Binary-safe payloads and repeated response headers**, including multipart uploads, cookies, compressed content, CBOR, MessagePack, and Protobuf
- **13 streaming presets**, including JSON sequences, CSV/TSV, XML, and binary formats — see [Interfaces and formats](docs/INTERFACES_AND_FORMATS.md)
- **Config validation** on startup (TLS, regex, duration parsing)
- **Auto-reconnecting backends** with ClientConn reuse and jittered exponential backoff
- **Two integration modes:** `BackendServer` (wrap `http.Handler`) and `RemoteHelper` (function-based)

---

## Architecture

- **Proxy Server:**  
  Runs both a gRPC server (for backend registration and messaging) and an HTTP/HTTPS/HTTP3 server (for client requests).  
  - Reads configuration from `config.json`.
  - Uses a structured list of allowed registrations to enforce per‑route authentication.
  - Implements caching (in‑memory or disk‑based).

- **Backend Applications:**  
  Connect to the proxy via gRPC, register their available routes, and handle forwarded HTTP requests.  
  A helper is provided so that existing net/http–based web applications can be wrapped with minimal changes.

---

## How It Works

1. **Backend Registration:**  
   A backend connects to the proxy’s gRPC server and sends a registration message with its available routes and a key.  
   The proxy checks each route against the allowed registrations defined in the configuration file. Only routes whose path matches a configured regex and whose key is correct are accepted.

2. **Request Forwarding:**  
   When the proxy receives an HTTP request, it looks up a matching registered route and forwards the request via gRPC.

3. **Response Relay & Caching:**  
   The backend processes the request and returns a response via gRPC, which the proxy relays to the client. Responses may also be cached.

4. **Load Balancing:**
   If multiple backend connections register the same domain/path route, HARP keeps them in one route pool and selects a backend according to `loadBalancingStrategy`. Route matching still uses the longest matching path first, so specific routes win before balancing is applied.

---

## Sequence Diagram

```mermaid
sequenceDiagram
    participant Client as Client
    participant Proxy as HARP Proxy
    participant GRPC as gRPC Server
    participant Backend as Backend Service
    participant Cache as Cache Store

    Client->>Proxy: HTTP Request (domain/path)
    Proxy->>Cache: Check for Cached Response
    alt Cache Hit
        Cache-->>Proxy: Cached Response
        Proxy->>Client: Return Cached Response
    else Cache Miss
        Proxy->>GRPC: Forward HTTP Request (gRPC message)
        GRPC->>Backend: Dispatch request via bidirectional stream
        Backend->>GRPC: Process request & return HTTP Response
        GRPC->>Proxy: Return HTTP Response over gRPC stream
        Proxy->>Cache: Store response (if cacheable)
        Proxy->>Client: Relay HTTP Response
    end

    note over Backend,Proxy: Backend registration occurs on startup<br/>with per‑route authentication.
```

---

## Installation & Usage

### Prerequisites

- [Go](https://golang.org) (v1.26.3 or later for the workspace; see `go.work`)
- [protoc](https://grpc.io/docs/protoc-installation/) (for regenerating proto code if needed)
- (Optional) QUIC-Go for HTTP/3 support
- (Optional) Docker / Docker Compose for the fastest local demo

### Docker Quickstart

```bash
docker compose up --build
curl http://localhost:8080/inspect/headers
curl -X POST http://localhost:8080/hooks/demo -d '{"hello":"world"}'
curl http://localhost:8080/hooks/events
```

See [docs/QUICKSTART.md](docs/QUICKSTART.md) for the full quickstart.

### Build & Run

1. **Configuration:**  
   Adjust the settings in `config.json` as required. See the [Configuration](#configuration) section below.

2. **Build everything (proxy + demos):**  
   ```bash
   make build
   ```

3. **Run the Proxy:**  
   ```bash
   make run
   # or directly:
   ./bin/harp-proxy -config config.json
   ```

4. **Run a Backend Example:**  
   ```bash
   make run-demo-simple
   ```

5. **Full demo workflow** (starts proxy, demo backend, sends a test request, then cleans up):
   ```bash
   make demo
   ```

---

## Configuration

The `config.json` file controls the proxy behavior:

| Setting | Type | Default | Description |
|---------|------|---------|-------------|
| `compatibilityMode` | string | empty | Set to `v1` during migration from pre-2.0 releases; `legacy` is accepted as an alias |
| `grpcPort` | string | `:50054` | gRPC server listen address |
| `httpPort` | string | `:8080` | HTTP server listen address |
| `http3Port` | string | `:8445` | HTTP/3 (QUIC) listen address |
| `enableGRPCTLS` | bool | `false` | Enable TLS for gRPC |
| `enableHTTPS` | bool | `false` | Enable HTTPS server |
| `enableHTTP3` | bool | `false` | Enable HTTP/3 (requires HTTPS) |
| `trustedProxyCIDRs` | string[] | `[]` | IP addresses or CIDRs of immediate proxies whose forwarded headers HARP may trust |
| `enableCache` | bool | `true` | Enable response caching |
| `cacheType` | string | `memory` | `memory` or `disk` |
| `cacheTTL` | string | `30m` | Cache entry TTL (Go duration) |
| `cacheMaxItems` | int | `1000` | Maximum entries in the in-memory cache |
| `loadBalancingStrategy` | string | `round_robin` | Backend selection: `round_robin`, `least_connections`, or `first` |
| `connectionPoolSize` | int | `100` | Maximum registered backend connections per domain/path route pool |
| `maxConcurrentRequests` | int | `1000` | Maximum concurrent non-WebSocket requests |
| `maxConcurrentWebSockets` | int | `256` | Independent maximum for concurrent WebSocket connections |
| `enableRateLimit` | bool | `true` | Enable per-IP rate limiting |
| `rateLimitPerSecond` | int | `100` | Max requests per second per IP |
| `maxRequestBodySize` | int | `10485760` | Max request body in bytes (10 MB) |
| `enableStreamingUploads` | bool | `false` | Stream eligible request bodies to compatible backends with bounded per-request flow control |
| `enableCORS` | bool | `false` | Enable CORS headers |
| `corsAllowedOrigins` | string | `*` | Allowed CORS origins |
| `enableAdminUI` | bool | `false` | Enable the built-in web admin dashboard |
| `adminPath` | string | `/admin` | Admin dashboard path when enabled |
| `adminUsername` | string | `admin` | Admin dashboard Basic Auth username |
| `adminPassword` | string | empty | Admin dashboard Basic Auth password; required when `enableAdminUI` is true unless `adminInsecureSkipAuth` is true |
| `adminInsecureSkipAuth` | bool | `false` | Explicitly disable Admin Basic Auth; intended only for isolated local testing |
| `adminAllowedCIDRs` | array | `[]` | Optional IP/CIDR allowlist for Admin UI and Admin API |
| `enableHealthCheck` | bool | `true` | Enable `/health`, `/healthz`, `/livez`, and `/readyz` endpoints |
| `enableMetrics` | bool | `true` | Enable `/metrics` + pprof |
| `metricsPort` | string | `:9091` | Metrics server listen address |
| `requestTimeout` | string | `30s` | Backend response timeout |
| `readTimeout` | string | `30s` | HTTP read timeout |
| `writeTimeout` | string | `30s` | HTTP write timeout |
| `idleTimeout` | string | `120s` | HTTP idle timeout |
| `maxHeaderSize` | int | `8192` | Max HTTP header bytes |
| `gracefulShutdownDelay` | string | `10s` | Drain time on SIGINT/SIGTERM |
| `logLevel` | string | `DEBUG` | Log level (`DEBUG`, `INFO`, …) |

**Allowed Registrations:**

```json
"allowedRegistration": [
  { "route": "/foobar/.*$", "key": "secret1", "username": "demo", "password": "route-secret" },
  { "route": "/lorem/.*$",  "key": "ipsum-key" },
  { "route": "/.*$",       "key": "master-key" }
]
```

When a backend registers, each route is checked against these rules. Only routes matching a rule regex with the correct key are accepted. Invalid regexes are caught at startup.
Set `username` and `password` on a rule to require HTTP Basic Auth before client requests are forwarded to matching registered routes. Leave `password` empty to keep that route open. If multiple rules match a registered route, the most specific rule wins, based on the longest route regex. This lets a catch-all registration coexist with route-specific passwords. The proxy strips the Basic Auth header after successful route authentication so route credentials are not sent to the backend.

---

## Makefile

A `Makefile` is provided for common workflows:

```bash
make              # fmt + vet + test + build
make build        # Build proxy, gateway, and all demo binaries
make build-gateway # Build just the harp-gateway agent
make build-tools   # Build ready-to-use CLI tools such as harpctl
make test         # Run all tests
make test-cover   # Tests with coverage report
make test-race    # Tests with Go race detector
make test-race-all # Race detector across all five workspace modules
make run          # Build and start the proxy
make run-gateway  # Build and start the gateway agent
make demo         # Full end-to-end demo (proxy + backend + curl)
make demo-admin   # End-to-end demo with the web admin UI enabled
make clean        # Remove build artifacts
make help         # Show all available targets
```

Header conversion measurements and tradeoffs are documented in
[HTTP header conversion performance](docs/HEADER_PERFORMANCE.md).
Parallel routing measurements are in
[Concurrent request performance](docs/CONCURRENCY_PERFORMANCE.md).

Override defaults with environment variables:

```bash
CONFIG=production.json make run
PROXY_ADDR=remote.host:50054 make run-demo-simple
```

---

## Examples

The **demos/** folder includes several backend examples:

1. **Simple Go Application (demos/simple-go):**  
   Registers a `/test` route and responds with a greeting.

2. **Multi‑Service Application (demos/multi-service-go):**  
   Registers multiple routes (e.g. math operations, hello, joke) and dispatches based on URL.

3. **Wrapper Example (demos/static-wrapper-go):**  
   Uses the HARP handler wrapper to directly integrate an existing net/http–based web application.

4. **complex-harp-server:**  
   A more complex example with multiple routes.

5. **Remote Helper (demos/remote-helper-go):**  
   A lightweight helper running on a home network that exposes local resources
   (Home Assistant state, local commands) to a public HARP proxy without
   requiring any inbound firewall rules.

6. **LLM Gateway Demo (demos/llm-gateway):**  
   Exposes local Ollama / LM Studio / llmster endpoints through your public
   HARP proxy (on any public host) using `harp-gateway` JSON config only.

7. **SSE Demo (demos/sse-go):**
   Streams Server-Sent Events through HARP with `RemoteHelper.RegisterSSE`.

8. **WebSocket Demo (demos/websocket-go):**
   Exposes a WebSocket echo server through HARP's full-duplex upgrade tunnel.

9. **Header Inspection Demo (demos/headers-go):**
   Shows `Forwarded`, `X-Forwarded-*`, `Via`, and `X-Request-ID` as seen by a
   backend behind HARP.

10. **Webhook Catcher Demo (demos/webhook-catcher-go):**
    A ready-to-use webhook sink that accepts `POST`, `PUT`, and `PATCH`
    requests under `/hooks/` and keeps recent events in memory for inspection.

---

## Production & Deployment

Deployment assets are included:

- [Dockerfile](Dockerfile)
- [docker-compose.yml](docker-compose.yml)
- [systemd units](deploy/systemd/)
- [production config example](deploy/configs/proxy.production.example.json)

Read [docs/PRODUCTION.md](docs/PRODUCTION.md) before exposing HARP publicly.
For positioning, see [docs/COMPARISON.md](docs/COMPARISON.md) and
[docs/PITCH.md](docs/PITCH.md). For release work, see
[docs/RELEASE.md](docs/RELEASE.md).

Project process files:

- [CONTRIBUTING.md](CONTRIBUTING.md)
- [SECURITY.md](SECURITY.md)
- [CHANGELOG.md](CHANGELOG.md)

---

## Using the Web Handler Wrapper

The `BackendServer` type in `harpserver/handler.go` and its `ListenAndServeHarp()` method lets you wrap an existing `http.Handler` so that your web application can be exposed via HARP with minimal changes.

**Multi-route support:** Populate the `Routes []RouteConfig` field to register different routes each served by their own `http.Handler`:

```go
server := &harpserver.BackendServer{
    Name:     "MyService",
    ProxyURL: "proxy.example.com:50054",
    Key:      "master-key",
    Domain:   ".*",
    Routes: []harpserver.RouteConfig{
        {Name: "API",    Path: "/api/",  Handler: apiRouter},
        {Name: "Static", Path: "/static/", Handler: staticHandler},
        {
            Name:       "Events",
            Path:       "/events/",
            Handler:    sseHandler,
            Streaming:  true,
            StreamType: "sse",
        },
    },
    ReconnectInterval: 5 * time.Second, // auto-reconnect on disconnect
}
server.ListenAndServeHarp()
```

Streaming routes support `http.Flusher`; SSE handlers can write `data: ...\n\n`
events and call `Flush()` just like they would behind a normal Go HTTP server.

Middleware follows standard Go `net/http` practice: wrap the handler before it
is registered with HARP. This keeps authentication, logging, compression,
request shaping, and custom headers composable without a HARP-specific
middleware DSL.

```go
func requestLogger(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        log.Printf("%s %s request_id=%s", r.Method, r.URL.Path, r.Header.Get("X-Request-ID"))
        next.ServeHTTP(w, r)
    })
}

server := &harpserver.BackendServer{
    Name:     "MyService",
    ProxyURL: "proxy.example.com:50054",
    Key:      "master-key",
    Domain:   ".*",
    Route:    "/",
    Handler:  requestLogger(myMux),
}
```

---

## Remote Helpers (OpenClaw / libreClaw use-case)

`RemoteHelper` (in `harpserver/helper.go`) enables a lightweight agent running
on a **private network** (e.g. a MacBook at home) to register function-based
route handlers with a **public HARP proxy** without needing open inbound ports.

This is the recommended approach for:
- Home automation bridges (Home Assistant, Apple HomeKit, …)
- IoT device proxies behind NAT
- Developer laptops exposing local services for testing

```go
helper := &harpserver.RemoteHelper{
    Name:              "HomeNetworkHelper",
    ProxyURL:          "proxy.example.com:50054",
    Key:               "master-key",
    Domain:            ".*",
    ReconnectInterval: 5 * time.Second,
}

// Register a route that queries the local Home Assistant instance.
helper.Register("/helper/homeassistant", "HomeAssistant",
    func(r *http.Request) (int, map[string]string, string) {
        entity := r.URL.Query().Get("entity")
        // Call http://localhost:8123/api/states/<entity> here …
        return 200, map[string]string{"Content-Type": "application/json"}, `{"state":"on"}`
    },
)

log.Fatal(helper.ListenAndServe()) // blocks; auto-reconnects on disconnect
```

See `demos/remote-helper-go/main.go` for a full working example.

---

## HARP Gateway Agent

The **harp-gateway** (`cmd/harp-gateway/`) is a standalone binary that exposes local HTTP services through a remote HARP proxy — configured entirely via a JSON file, no Go code required. Install it on a Raspberry Pi, NAS, or any machine on your home network and describe which local services to publish:

```bash
make build-gateway
./bin/harp-gateway -config gateway.json
```

### Gateway Config (`gateway.json`)

```json
{
  "name": "raspi-gateway",
  "proxyURL": "proxy.example.com:50054",
  "key": "master-key",
  "domain": ".*",
  "reconnectInterval": "5s",
  "upstreamMaxIdleConns": 200,
  "upstreamMaxIdleConnsPerHost": 100,
  "upstreamMaxConnsPerHost": 0,
  "services": [
    {
      "name": "Home Assistant",
      "route": "/homeassistant/",
      "upstream": "http://localhost:8123",
      "stripPrefix": true,
      "streaming": true,
      "streamingType": "sse",
      "addHeaders": {
        "Authorization": "Bearer YOUR_HA_TOKEN"
      },
      "timeoutSeconds": 15
    },
    {
      "name": "Pi-hole Admin",
      "route": "/pihole/",
      "upstream": "http://localhost:80/admin",
      "stripPrefix": true
    },
    {
      "name": "Grafana",
      "route": "/grafana/",
      "upstream": "http://localhost:3000",
      "stripPrefix": true
    }
  ]
}
```

### Service Config Fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `name` | string | *required* | Human-readable service label |
| `route` | string | *required* | Public path prefix registered with the proxy |
| `upstream` | string | *required* | Base URL using `http`, `https`, `ws`, `wss`, or `h2c` |
| `unixSocket` | string | empty | Absolute Unix socket path; use with an `http` or `ws` upstream URL |
| `upstreamHost` | string | upstream host | Override the HTTP Host header for virtual hosts |
| `stripPrefix` | bool | `false` | Remove the route prefix before forwarding (e.g. `/pihole/admin/index` → `/admin/index`) |
| `streaming` | bool | `false` | Enable chunked streaming relay for long-lived responses (SSE/token streams) |
| `streamingType` | string | `chunked` | `chunked`, `sse`, `ndjson`, `text`, `json-seq`, `csv`, `tsv`, `xml`, `binary`, `cbor`, `cbor-seq`, `msgpack`, or `protobuf`; supported MIME aliases also work; setting it enables streaming |
| `addHeaders` | object | `{}` | Extra headers injected into every upstream request (auth tokens, API keys, …) |
| `timeoutSeconds` | int | `30` | Per-request timeout; streaming routes and WebSocket upgrades use no gateway timeout when set to `0` |

### How It Works

1. The gateway reads `gateway.json` and registers one HARP route per service.
2. When a client hits `https://proxy.example.com/homeassistant/api/states`, the HARP proxy forwards the request to the gateway over gRPC.
3. The gateway strips the `/homeassistant` prefix (if configured), adds any extra headers, and forwards to `http://localhost:8123/api/states`.
4. The upstream response is relayed back through gRPC to the proxy and then to the client.

Auto-reconnect is built in. `reconnectInterval` is the initial retry delay;
repeated failures use jittered exponential backoff toward a roughly one-minute
ceiling, avoiding a
reconnect stampede when many gateways lose the proxy simultaneously. The gRPC
`ClientConn` is retained across stream reconnects, and the backoff resets after
a stable connection. Go integrations can use `ListenAndServeContext` or
`ListenAndServeHarpContext` for immediate cancellation during shutdown.

Route pools skip failed streams immediately. If sending an idempotent request
(`GET`, `HEAD`, `QUERY`, `PUT`, `DELETE`, `OPTIONS`, or `TRACE`) fails, HARP retries once
on another healthy pooled backend. Non-idempotent `POST`, `PATCH`, and `CONNECT`
requests are never duplicated automatically.

`connectionPoolSize` now limits backend connections per route as its name
implies. Older releases accidentally used this value only to size the memory
cache; set `cacheMaxItems` when an explicit cache capacity is required.

For rolling migrations from pre-2.0 releases, set `compatibilityMode` to `v1`.
This restores the legacy combined domain/path regular-expression matching,
uses `connectionPoolSize * 10` as the memory-cache capacity when
`cacheMaxItems` is unset, leaves backend connection pools unlimited, and leaves
WebSockets unlimited when `maxConcurrentWebSockets` is unset. Explicit
`cacheMaxItems` and `maxConcurrentWebSockets` values still take precedence;
`connectionPoolSize` retains only its v1 cache-sizing meaning in this mode.
Remove the mode after all route patterns and capacity settings have been
migrated. Admin authentication and other security validation are never relaxed
by compatibility mode.

HARP behaves like a standard reverse proxy for forwarded request metadata:
hop-by-hop headers such as `Connection`, `Keep-Alive`, `TE`, `Trailer`,
`Transfer-Encoding`, `Upgrade`, and custom headers named by `Connection` are
stripped before normal HTTP requests are sent to a backend. `Forwarded`,
`X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto`,
`X-Forwarded-Port`, and `Via` are populated so backends can reconstruct the
public request context and identify the proxy chain. WebSocket upgrades keep
`Connection` and `Upgrade` only on the dedicated WebSocket tunnel path.
`X-Request-ID` is propagated when supplied by the client and generated otherwise;
backend handlers also see `r.Host` from `X-Forwarded-Host` when available.

By default HARP discards incoming `Forwarded`, `X-Forwarded-*`, and `X-Real-IP`
headers and constructs its own forwarding metadata. When HARP is behind a
trusted TLS edge, configure `trustedProxyCIDRs` with the edge's immediate
source IP addresses or networks, for example `["10.0.0.10/32", "2001:db8::/64"]`.
The edge must remove or sanitize untrusted client-supplied forwarding headers
before setting them. Existing installations relying on forwarded host or
scheme headers must configure their edge's addresses when upgrading. Do not
trust a network containing untrusted clients. Rate limiting continues to use
the directly connected peer address, even for trusted edges.

See [cmd/harp-gateway/gateway-example.json](cmd/harp-gateway/gateway-example.json) for the full example config.
For Unix sockets, HTTP/2, WebSockets, and binary streaming, see
[Interfaces and formats](docs/INTERFACES_AND_FORMATS.md) and the
[multi-interface gateway example](cmd/harp-gateway/gateway-interfaces.json).
For a ready-to-use home-LLM setup, see [demos/llm-gateway](demos/llm-gateway/).

---

## Ready-to-use Tools

### harpctl

`harpctl` is a small operations CLI for a running HARP proxy:

```bash
make build-tools
./bin/harpctl health -addr http://localhost:8080
./bin/harpctl ready -addr http://localhost:8080
./bin/harpctl wait -addr http://localhost:8080 -timeout 30s
./bin/harpctl metrics -addr http://localhost:9091
```

It uses the standard health endpoints (`/healthz`, `/readyz`, `/livez`) and
the metrics endpoint without requiring shell-specific curl scripts.

### Webhook Catcher

The webhook catcher demo can be used as a small temporary receiver for GitHub,
Stripe, Home Assistant, or custom webhook testing:

```bash
make run-demo-webhook-catcher
curl -X POST http://localhost:8080/hooks/demo -d '{"hello":"world"}'
curl http://localhost:8080/hooks/events
```

---

## Observability

When `enableMetrics` is `true`, a separate HTTP server starts on `metricsPort` exposing:

| Endpoint | Description |
|----------|-------------|
| `/metrics` | JSON metrics including request/cache/error totals, per-route durations, `inflight_requests`, `active_websockets`, `active_streams`, memory, and scheduler stats |
| `/health` | Backwards-compatible health check with uptime and connected backend count |
| `/healthz` | Kubernetes-style general health check |
| `/livez` | Liveness check: process is alive |
| `/readyz` | Readiness check: proxy has completed startup |
| `/debug/pprof/` | Go pprof profiling endpoints |
| `/debug/vars` | expvar variables |

Every proxied response includes an `X-Request-ID` header for end-to-end tracing.

## Web Admin UI

Set `enableAdminUI` to `true` to serve a lightweight dashboard at `adminPath`
(default `/admin`). It shows current backend routes, request counters, cache
state, load-balancing strategy, Admin security posture, and Go runtime scheduler
metrics. Runtime samples and sorted route snapshots are briefly shared between
concurrent refreshes to keep polling overhead low. When enabled, Admin Basic Auth is required by default: set
`adminPassword`, and optionally restrict access further with `adminAllowedCIDRs`.
Use `adminInsecureSkipAuth: true` only for isolated local testing. Keep the UI
disabled on public deployments unless the surrounding network or reverse proxy
also restricts access.

Run the admin demo:

```bash
make demo-admin
```

The demo uses `admin/admin-demo` for the admin UI and `demo/route-demo` for
the protected proxied route.

---

## License

HARP is released under the GPL License. See [LICENSE](./LICENSE) for details.
