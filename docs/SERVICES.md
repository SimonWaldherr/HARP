# Versioned services, leases, and load balancing

The service protocol is opt-in. Existing gateway configurations, Go helpers,
shared-key clients and identity clients retain their existing exchange unless
`registration` / `Registration` is set. Upgrade the proxy before enabling it.

## Enable a service replica

Add this to a gateway configuration (alongside its existing proxy, TLS, key or
identity, domain and services):

```json
{
  "registration": {
    "leaseSeconds": 30,
    "weight": 3,
    "maxInflight": 100,
    "drainFile": "/run/harp/drain"
  },
  "healthCheckURL": "http://127.0.0.1:8080/readyz"
}
```

`registration: {}` enables defaults: protocol v1, a 30-second lease, weight 1,
unlimited inflight requests, ready, and no drain file. Accepted lease durations
are 3–300 seconds; weights are 1–1000. Zero means the default duration/weight.
`maxInflight` zero means unlimited. Limits and state apply to one gateway/backend
stream across all its services, not independently to each route.

The optional `healthCheckURL` is polled in the background. Only 2xx responses are
healthy; failures, redirects and timeouts are unhealthy. The gateway starts
unready until the first successful probe. Each probe has a two-second timeout;
polling runs approximately once per second, subject to probe duration. A failed
check withdraws all services on this gateway from new-request selection at the
next renewal. Use one gateway per independently monitored replica when services
need different health states. Omitting this setting leaves readiness under SDK
or static configuration control.

Creating `drainFile` makes the replica stop receiving new requests at the next
renewal. Existing requests, WebSockets and SSE streams continue. Removing it
allows new requests again if the replica is ready. If the file cannot be checked,
the replica drains conservatively. Stop the process only after its inflight count
has reached zero if existing sessions must finish. `initiallyUnready: true` can
keep a replica registered but unavailable; in the SDK a State callback can later
change readiness.

Go helpers expose identical options:

```go
var ready, draining atomic.Bool
ready.Store(true)

backend := &harpserver.BackendServer{
    // Name, ProxyURL, Domain, Route, Handler, Key or Identity, TLS ...
    ReconnectInterval: 5 * time.Second,
    Registration: &harpserver.RegistrationOptions{
        LeaseSeconds: 30,
        Weight: 3,
        MaxInflight: 100,
        State: func() harpserver.EndpointState {
            return harpserver.EndpointState{
                Ready: ready.Load(), Draining: draining.Load(),
            }
        },
    },
}
```

`RemoteHelper.Registration` works the same way. State callbacks must be safe for
concurrent access and return promptly. They are sampled at registration and each
renewal; external probes should update local state in the background.

## Load balancing

Select a strategy in the **proxy** configuration:

```json
{
  "loadBalancingStrategy": "weighted_round_robin"
}
```

| Strategy | Selection |
|---|---|
| `round_robin` | Existing default: equal turns among eligible replicas. |
| `first` | First eligible replica; useful for active/passive operation. |
| `least_connections` | Fewest inflight requests and long-lived sessions. |
| `weighted_round_robin` | Smooth weighted turns; weights 1 and 3 yield approximately 25% and 75% under steady eligibility. |
| `weighted_least_connections` | Lowest inflight count divided by weight; equal scores rotate. |

All strategies skip failed streams, expired leases, unready/draining replicas
and replicas at their inflight limit. Legacy replicas have weight 1 and no new
lease or per-instance limit. The original `connectionPoolSize` continues to limit
the number of connected replicas per route; it is distinct from `maxInflight`.

Round-robin, first, and weighted round-robin reserve capacity atomically, so
concurrent HTTP requests cannot all claim the same last slot, even when a backend
serves multiple routes. Least-connections strategies keep selection and
reservation serialized to preserve their least-loaded choice. Request processing
runs outside that section. Capacity is released on completion, authentication
failure, cancellation or forwarding error. WebSocket/SSE lifetimes count as active
requests. Weighted strategies apply to new requests; existing sessions remain on
their original replica. No non-idempotent requests are replayed during failover.

See [Concurrent request performance](CONCURRENCY_PERFORMANCE.md) for routing
synchronization, parallel benchmarks, and their limitations.

A service is still identified by its registered domain selector and literal path.
Replicas must register the same domain/path to share a pool. Pool members must
agree on HTTP access settings when versioned services or node identities are
involved. Different weights and capacity limits are allowed for different replicas.

## Exchange and failure behavior

1. The SDK sends a `ServiceHello` before registering any routes. Protocol v1 and
   `leases-v1`, `endpoint-state-v1`, `balancing-v1` are negotiated. Old proxies
   reject the unfamiliar hello before publishing anything. No automatic downgrade
   is attempted. Direct wire clients may also request v1 on Registration.
2. Shared-key or Ed25519 authentication follows. Signed registrations bind the
   version, capabilities, requested lease, weight and limits to the same fresh
   challenge as the route list.
3. The proxy acknowledges accepted routes with versioned service descriptors
   (`id`, `version: 1`, resolved route, `mode: http`) and a unique lease ID, duration
   and expiry. Service IDs are deterministic across replicas and reconnects;
   lease IDs belong to one stream and change on reconnect.
4. The SDK renews every third of the negotiated duration, reporting readiness and
   drain state. Each renewal needs the stream's lease ID and an increasing sequence
   number. It waits for confirmation before issuing another renewal.
5. The proxy refuses stale, foreign or expired renewals. Expired leases cannot be
   revived; a new registration is required. Endpoint selection checks expiry even
   before the periodic cleanup runs. The SDK also closes an unacknowledged lease
   after its timeout and follows its existing reconnect/fallback-relay settings.

After protocol negotiation, client and server handshake waits are bounded.
Identity policy revocation continues to be checked independently and is not
deferred until lease expiry.
Existing behavior on an unreadable identity policy remains fail-closed.

A known versioned service with no eligible replica returns **503**, rather than
falling through to a broader route or returning 404. Its resource stays in the
proxy's in-memory catalog even after the last stream disconnects. This prevents
an unavailable specific route from accidentally exposing a catch-all handler.
Legacy-only routing retains its previous fallback behavior.

This catalog is local to a proxy process. It survives stream replacement, not a
proxy restart; reconnecting agents repopulate it with the same deterministic IDs.
No distributed store, cross-relay cache replication, direct P2P transport or opaque
tunnel mode is introduced by this protocol version. Different proxies still need
consistent policies and suitable public traffic routing.

## Operations

The admin UI and `harpctl status` show protocol version, capabilities, readiness,
drain state, lease expiry, eligibility, weight, inflight count and limit. The route
inventory exposes versioned service IDs and includes offline retained services.

The proxy's `maxServices` bounds new versioned service resources (default 10,000),
counting existing domain/path pools. Legacy registration behavior is unchanged.
To remove an intentionally retired **offline** service:

```sh
harpctl forget-service -addr https://relay.example.com -service-id svc-...
```

The command uses `HARP_ADMIN_PASSWORD`, `-username` and `-admin-path` just like
`status`. It calls the authenticated `DELETE /admin/api/services/{id}` endpoint.
Connected services, including draining ones, return 409 and cannot be removed.
Removing an offline resource also removes its routing reservation, allowing a
broader route to match again. A subsequent valid registration can recreate it.
