# Optional identities, policy, and relay failover

Existing `allowedRegistration` rules, shared keys, Go helper calls, gateway JSON,
and clients continue to work. All new features are opt-in. No existing protobuf
field numbers or RPCs changed. Upgraded helpers without `identity` still send the
legacy registration first. Public-key mode requires an upgraded proxy and current
route semantics (`compatibilityMode` empty or `current`); it never falls back to
a shared key after an authentication failure.

## Create and approve an identity

```sh
harpctl keygen -out node.pem -node-id home-gateway
harpctl identity -key node.pem -node-id home-gateway
```

`keygen` creates an Ed25519 PKCS#8 PEM private key with mode 0600 and refuses to
overwrite an existing file. Both commands print the public node configuration.
Keep the private key on the gateway. An explicit node ID survives key rotation;
when omitted, the default ID is derived from the public key.

Add the printed node to an identity policy, e.g. `/etc/harp/identity.json`:

```json
{
  "nodes": [{
    "id": "home-gateway",
    "publicKeys": ["REPLACE_WITH_BASE64_PUBLIC_KEY"],
    "tags": ["home"],
    "state": "approved"
  }],
  "grants": [{
    "subjects": ["tag:home"],
    "domains": ["home\\.example\\.com"],
    "paths": ["/homeassistant/"],
    "methods": ["GET", "HEAD", "POST"],
    "username": "family",
    "password": "REPLACE_WITH_ROUTE_PASSWORD"
  }]
}
```

Reference it from the proxy configuration:

```json
{
  "identityPolicyFile": "/etc/harp/identity.json",
  "enableGRPCTLS": true,
  "grpcTLSCert": "/etc/harp/relay.crt",
  "grpcTLSKey": "/etc/harp/relay.key"
}
```

Alternatively, embed the same policy as `identityPolicy` in the normal proxy
configuration. An external file replaces the inline policy and supports runtime
updates. Use an atomic file replacement: active identity connections revalidate
once per second. Revoked/expired nodes, removed keys, unavailable or malformed
policy files, removed grants, and changed route access settings cause affected
connections to close. Helpers then reconnect and reauthenticate. Shared-key
connections remain governed by the original registration configuration.

Gateway configuration:

```json
{
  "name": "home-gateway",
  "proxyURL": "relay.example.com:50054",
  "identity": {
    "nodeId": "home-gateway",
    "privateKeyFile": "/etc/harp/node.pem"
  },
  "tls": {},
  "domain": "home\\.example\\.com",
  "services": [{
    "name": "Home Assistant",
    "route": "/homeassistant/",
    "upstream": "http://localhost:8123",
    "stripPrefix": true
  }]
}
```

`tls: {}` enables normal certificate and hostname verification with the system
CA roots. For a private CA, use `tls.caFile`; `tls.serverName` can specify the
expected certificate hostname. `tls.certFile` and `tls.keyFile` enable a client
certificate. On the proxy, optional `grpcTLSClientCA` requires trusted client
certificates for **all** gRPC connections, including legacy clients. A client
certificate secures transport admission; route authorization still uses a shared
key or the Ed25519 identity. There is no certificate-verification bypass option.

The Go `RemoteHelper` and `BackendServer` types expose the same options through
`Identity: &harpserver.IdentityOptions{...}` and `TLS: &harpserver.TLSOptions{...}`.
Plaintext gRPC remains available for legacy/local deployments. Signatures alone
do not encrypt HTTP content or authenticate the proxy; use verified TLS remotely.

## Grant semantics

- Nodes get tags from the operator's policy, never from client claims.
- Subjects are `node:<id>` or `tag:<tag>`; no matching grant means no publication.
- `domains` lists exact allowed **registration regex strings**. The policy and
  gateway strings must match. A grant for `home\.example\.com` does not permit
  the gateway to register `.*`. This avoids treating an untrusted regex as a host.
- `paths` contains literal path prefixes with segment boundaries. `/api` permits
  `/api` and `/api/users`, but not `/apix`. Noncanonical, encoded, or traversal
  registration paths are rejected for identity clients.
- The most specific matching prefix wins; ties use policy order. Rules do not
  union permissions. These grants authorize the registered route and attach its
  access settings, rather than defining subpath overrides inside a broad route.
  Register sensitive subpaths separately or enforce them in the application.
- `methods` omitted/empty permits all methods; otherwise only listed methods are
  forwarded (others return 405). Include `HEAD` or `OPTIONS` explicitly if needed.
- `username`/`password` configure the existing HTTP Basic Auth gate. Omitting the
  password means the HTTP route is public. Publisher identity does not implicitly
  authenticate an HTTP caller. Group/OIDC authentication can remain at the edge.
- Mixed legacy/identity replicas cannot join the same domain/path pool with
  conflicting credentials or method permissions. Legacy-only pool behavior stays
  unchanged.
- Only accepted routes are acknowledged to identity clients. Failed publication
  never silently downgrades to shared-key authorization.

Node states are `pending`, `approved`, and `revoked`; omitted state means approved
for explicitly configured nodes. Optional `expiresAt` is an RFC3339 timestamp.
For key rotation, add a second public key to the same node, switch the gateway's
key file, then remove the old key. Removing the old key disconnects sessions that
authenticated with it, without affecting other nodes.

## One-time enrollment

```sh
harpctl enrollment -node-id home-gateway -ttl 1h
```

This prints a random token and an `enrollment` entry. Add **only the entry** to the
external policy's `enrollments` array, optionally adding server-assigned `tags`
and `nodeExpiresAt`. Deliver the token separately to a mode-0600 gateway file and
set `identity.enrollmentTokenFile` to that path. Generate the gateway key locally
with `harpctl keygen` and use the enrollment's exact `nodeId`.

Enrollment requires verified TLS on the helper and TLS on the proxy connection.
The gateway proves possession of its private key before enrollment. The proxy
checks the token's SHA-256 digest, node ID, and expiry, then atomically replaces
the policy file with the new approved node and the consumed enrollment removed.
The directory must be writable by the proxy. A token cannot replace an existing
node, including a revoked one. The token is bound to the signed registration.
Existing approved nodes reconnect by key without consuming a token again.
After enrollment, remove `enrollmentTokenFile` from the gateway configuration and
delete the token file; keep the private key.

Use one writer/proxy process per enrollment policy file. The in-process lock
prevents concurrent token consumption; a distributed policy store and concurrent
external policy editing are not provided. During enrollment, coordinate operator
edits with that writer. For multiple relays, distribute the resulting approved
public-node policy after enrollment, or preapprove the key on each relay.

## Fallback relays

Optional gateway `proxyURLs` (Go: `ProxyURLs`) lists alternatives after `proxyURL`.
Clients retain a gRPC connection object per target and rotate through them after
failure with jittered backoff. Identity/failover handshakes are bounded to 30 seconds so an
unreachable target does not prevent failover indefinitely. `RemoteHelper` always
reconnects; `BackendServer` retains its existing requirement of a positive
`ReconnectInterval` to reconnect. TLS and identity settings apply to every target;
use certificates appropriate to each target or a deliberately shared server name.

This is agent-side relay failover. Configure identical authorization on each
relay and arrange public DNS/load-balancer routing to the active service. It does
not replicate HTTP cache, synchronize proxy state, or move existing requests,
WebSockets, or SSE sessions between relays. No non-idempotent traffic is replayed.

## Operations and architecture

`harpctl status -addr https://relay.example.com` reads the existing protected admin
API. Supply the admin password through `HARP_ADMIN_PASSWORD`; use `-username` and
`-admin-path` for non-default admin settings.

The admin UI/API now shows node approvals, tags and expiry, connection IDs, node
IDs, authentication type, connection time, last application-message activity,
inflight requests and protobuf payload byte counters. Counters exclude gRPC/TLS
framing and keepalive traffic. Each route also has a deterministic service ID
derived from its domain/path, stable across reconnects and replica replacement.
Offline nodes remain in the policy. Legacy route inventory remains stream-backed;
the optional [service protocol](SERVICES.md) adds renewable registrations and
retained service resources independent of individual connections.

Identity/policy code is separate from forwarding code and can be updated without
restarting the proxy. HARP continues to terminate and inspect HTTP at the relay
for routing, authentication and caching. This change does not add a VPN, NAT hole
punching, direct client connections, opaque end-to-end encrypted forwarding,
OIDC/group identity, or a distributed control-plane service. Those require their
own protocol, deployment and trust model; the relay remains the supported data path.
