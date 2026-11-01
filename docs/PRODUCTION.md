# Production Guide

HARP is useful when backends cannot be reached directly by a public proxy.
Backends connect outward over gRPC and register the routes they serve.

For optional per-node public keys, live revocation, enrollment, verified gateway
TLS, and fallback relays, see [Identity and relay failover](IDENTITY.md).

## Baseline Deployment

Run HARP behind an established edge proxy or load balancer when possible:

```text
Internet -> TLS edge (Nginx/Traefik/ELB) -> HARP HTTP port
Private backend -> outbound gRPC -> HARP gRPC port
```

Recommended defaults:

- Keep `enableAdminUI` disabled publicly unless protected by Basic Auth and `adminAllowedCIDRs`.
- Bind metrics to loopback, for example `127.0.0.1:9091`.
- Use long random route keys in `allowedRegistration`.
- Prefer specific route regexes over catch-all rules.
- Keep `maxRequestBodySize`, `maxHeaderSize`, rate limits, and timeouts enabled.
- Use `loadBalancingStrategy: "round_robin"` when multiple agents serve the same route.
- Use an external TLS edge for certificate automation unless you explicitly need HARP HTTPS/HTTP3.
- Set `trustedProxyCIDRs` to the immediate TLS edge addresses when it supplies
  forwarding headers. HARP discards these headers from other peers. Ensure the
  trusted edge sanitizes client-supplied forwarding headers; rate limiting still
  applies to the directly connected peer, not the forwarded client IP.

## Admin UI

Admin is off by default. If enabled:

```json
{
  "enableAdminUI": true,
  "adminPath": "/admin",
  "adminUsername": "admin",
  "adminPassword": "replace-with-long-random-password",
  "adminInsecureSkipAuth": false,
  "adminAllowedCIDRs": ["127.0.0.1/32", "::1/128"]
}
```

`adminInsecureSkipAuth` is intended only for isolated local testing. Do not use
it on a public interface.

## Caching

When `enableCache` is true, HARP caches eligible non-streaming `GET` and
[`QUERY`](https://www.rfc-editor.org/rfc/rfc10008.html) responses with status
200 for the configured `cacheTTL`. QUERY cache keys include the request body
and forwarded content metadata; QUERY and GET entries are separate. `HEAD` can
reuse a cached `GET` response. Requests containing cookies, forwarded authorization, range or
conditional headers bypass the cache. Noncanonical header maps injected by
middleware also bypass it. Route Basic Auth is checked first and removed before
forwarding; a response behind a shared route credential can be cached if its
other headers allow it.

Responses with cookies, `Pragma`, `Expires`, `Age`, `Content-Range`, `Vary: *`,
or `Cache-Control` directives other than `public`, `no-transform`, and
`immutable` are not stored.
HARP also avoids storing responses that vary on headers excluded from cache
keys. Request cache directives bypass caching, except `only-if-cached`, which
returns 504 on a miss. A matching available backend is still required for a
cache lookup.

The cache key includes the request host, URL, body and all values of forwarded
headers except `Cache-Control`, `Pragma`, `Via`, `Forwarded`, `X-Request-ID`
and `X-Forwarded-For`. A response that varies on an excluded header is not
stored. This is a conservative cache, not a complete HTTP freshness
implementation. Disable it for private or dynamic routes unless the backend
supplies correct cache and `Vary` headers. Changing the cache-key format makes
existing disk entries unreachable; clear the cache or remove the old cache
directory to reclaim that space.

HARP forwards `QUERY` requests and their bodies to the backend and treats them
as idempotent for retry purposes. When local CORS handling is enabled, its
preflight response permits `QUERY`; it does not advertise backend query formats
or forward `OPTIONS` discovery requests. Configure route method restrictions to
allow `QUERY` where needed.

Requests exceeding `maxRequestBodySize` are rejected with 413. A body shorter
than its declared `Content-Length` is rejected with 400 before forwarding when
request buffering is used. `enableStreamingUploads` opts into incremental
forwarding; the backend can observe partial content before a size or read error
is detected. See [Interfaces and formats](INTERFACES_AND_FORMATS.md) for the
limits and compatibility behavior.

## Trace context

HARP forwards the W3C `traceparent` and `tracestate` request headers and, when
local CORS handling is enabled, permits them in preflight responses. Set
`HARP_TRACING_ENABLED=true` on the proxy and gateway to enable OpenTelemetry
spans and OTLP/HTTP export. The standard `OTEL_EXPORTER_OTLP_ENDPOINT`,
`OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_TRACES_SAMPLER`, and
`OTEL_TRACES_SAMPLER_ARG` environment variables configure export and sampling.
The exporter defaults to `http://localhost:4318` when no endpoint is set.

The proxy records a server span and cache/retry events. The backend bridge
records a server span and the gateway records a client span for the upstream.
Embedded Go backends can install their own OpenTelemetry tracer provider;
without one the instrumentation is a no-op. HTTP request and response bodies,
header values, URLs and credentials are not recorded as span attributes.
Forwarded trace headers participate in cache keys, so requests with different
trace context do not share entries. Avoid sensitive information in trace context.

## Load Balancing

See [Versioned services and leases](SERVICES.md) for optional weighted strategies,
health/readiness, drain mode, per-replica limits, and retained offline service IDs.

When multiple backends register the same domain/path route, HARP creates one
route pool.

Strategies:

- `round_robin`: spread requests across available backend connections.
- `least_connections`: prefer the healthy backend with the fewest inflight
  requests and long-lived connections.
- `first`: always use the first registered backend. Useful for deterministic
  debugging or active/passive operational models.

For rolling upgrades from pre-2.0 HARP releases, temporarily set
`compatibilityMode` to `v1`; see the migration notes in the README. This mode
does not weaken Admin authentication or registration keys.

Set `connectionPoolSize` to cap registered backend streams per route. Failed
streams are removed from selection immediately; idempotent requests can fail
over once to another healthy stream. Size the memory cache independently with
`cacheMaxItems`.

## systemd

Install binaries and config:

```bash
sudo install -d -o harp -g harp /etc/harp /var/lib/harp
sudo install -m 0755 bin/harp-proxy /usr/local/bin/harp-proxy
sudo install -m 0640 deploy/configs/proxy.production.example.json /etc/harp/config.json
sudo install -m 0644 deploy/systemd/harp-proxy.service /etc/systemd/system/harp-proxy.service
sudo systemctl daemon-reload
sudo systemctl enable --now harp-proxy
```

Create the `harp` user before installing:

```bash
sudo useradd --system --home /var/lib/harp --shell /usr/sbin/nologin harp
```

## Operational Checks

```bash
harpctl ready -addr http://127.0.0.1:8080
harpctl metrics -addr http://127.0.0.1:9091
journalctl -u harp-proxy -f
```

## Security Checklist

- [ ] Replace every example key and password.
- [ ] Restrict Admin with `adminAllowedCIDRs`.
- [ ] Keep metrics private or behind authentication.
- [ ] Put TLS at the edge or configure HARP TLS explicitly.
- [ ] Use route-specific registration rules.
- [ ] Review cache behavior for private data.
- [ ] Monitor `backend_errors`, `active_connections`, and `rate_limited`.
- [ ] Run upgrades through a staging proxy first.
