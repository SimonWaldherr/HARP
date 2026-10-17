# Private TCP connections through HARP

`harp-tunnel` connects two private systems through a public HARP relay. Both
agents initiate outbound TLS/gRPC connections; neither private network needs
inbound port forwarding. This is an optional TCP relay, not a VPN, UDP transport,
direct P2P connection, or distributed control plane.

```text
Application A → localhost:2222 → agent A ═TLS═ public HARP ═TLS═ agent B → localhost:22
```

The private service does **not** become an HTTP route or a public TCP listener.
Only agents authorized to connect to its exact service name can use it. Existing
HTTP registration, shared keys, routes, clients, and load balancing remain
unchanged. The new `Tunnel` RPC requires upgraded agents and relay, and is disabled
by default.

## Quick start: SSH between private systems

Build with `make build-proxy build-tools`. Merge the following into the public
proxy configuration, using a real certificate for `relay.example.com`:

```json
{
  "grpcPort": ":50054",
  "enableGRPCTLS": true,
  "grpcTLSCert": "/etc/harp/relay.crt",
  "grpcTLSKey": "/etc/harp/relay.key",
  "enablePrivateTunnels": true,
  "privateTunnelMaxConnections": 1024,
  "privateTunnels": [{
    "service": "nas-ssh",
    "publishKey": "REPLACE_WITH_RANDOM_PUBLISH_SECRET",
    "connectKey": "REPLACE_WITH_DIFFERENT_RANDOM_CONNECT_SECRET"
  }]
}
```

Expose the relay's gRPC port to both agents. Protect its administrative interface
separately. Generate two distinct strong secrets (for example, `openssl rand -hex
32` twice), distribute each only to the corresponding agent, and restrict config
file permissions. No private target address is supplied by the connecting client.

On system B, save `target.json`:

```json
{
  "proxyURL": "relay.example.com:50054",
  "tls": {},
  "publish": [{
    "service": "nas-ssh",
    "target": "127.0.0.1:22",
    "key": "REPLACE_WITH_RANDOM_PUBLISH_SECRET"
  }]
}
```

On system A, save `client.json`:

```json
{
  "proxyURL": "relay.example.com:50054",
  "tls": {},
  "connect": [{
    "service": "nas-ssh",
    "listen": "127.0.0.1:2222",
    "key": "REPLACE_WITH_DIFFERENT_RANDOM_CONNECT_SECRET"
  }]
}
```

Run `harp-proxy -config config.json` on the relay, `harp-tunnel -config target.json`
on B, and `harp-tunnel -config client.json` on A. Then, from A:

```sh
ssh -p 2222 user@127.0.0.1
```

SSH still authenticates the target host and user. The same tunnel carries other
TCP protocols such as HTTPS or databases. Applications must use their own
authentication. Any local process able to connect to A's listener can use its
agent's authorization. Non-loopback listeners require explicit
`"allowRemoteClients": true`; protect such listeners with host firewall rules.

`tls: {}` verifies the relay certificate against system roots. A private CA can
be configured with `tls.caFile`, and `tls.serverName` selects the expected server
hostname. Optional mutual TLS uses `tls.certFile` and `tls.keyFile`. There is no
insecure certificate-verification option. TLS terminates at the public relay:
use SSH or application-level TLS for end-to-end confidentiality from the relay.

## Optional Ed25519 identities

Instead of shared secrets, create and preapprove a distinct identity for each
agent using [the identity workflow](IDENTITY.md). Omit the per-service `key` and
add this to each agent, using its own node ID and private key:

```json
{
  "identity": {"nodeId": "nas", "privateKeyFile": "/etc/harp/nas.pem"}
}
```

Add dedicated grants to the relay's identity policy alongside its `nodes`:

```json
{
  "tunnelGrants": [
    {"subjects": ["node:nas"], "services": ["nas-ssh"], "actions": ["publish"]},
    {"subjects": ["tag:laptops"], "services": ["nas-ssh"], "actions": ["connect"]}
  ]
}
```

This is a policy fragment, not a complete policy: both nodes must be approved,
have their public keys registered, and tags must be assigned by the operator.
No matching grant means access denied. HTTP grants do not authorize private
tunnels, and private grants do not authorize HTTP registration. Public-key-only
services do not need entries in `privateTunnels`. Tunnel enrollment is not
supported; preapprove nodes first. Identity mode never falls back to shared keys.

The authentication signature binds the role, service, attachment ticket, limits,
and fresh relay challenge. Attachments use single-use random tickets bound to the
selected publisher's identity and service. External `identityPolicyFile` changes
are checked once per second; revoked nodes/keys/grants terminate affected active
connections. Update policy files atomically. Shared-key changes require restarting
the relay.

## Load balancing, limits, and failures

Multiple publishers may advertise the same service. New TCP connections use the
relay's existing `loadBalancingStrategy`, including `weighted_round_robin` and
`weighted_least_connections`. A publication's optional `weight` is 1 by default
(maximum 1000); `maxConnections` defaults to 100 on both publishers and local
forwarders. The relay's `privateTunnelMaxConnections` defaults to 1024 active
connections and separately caps publisher control streams. At capacity, new
connections are refused; established connections are never moved between targets.

Each TCP connection has independent bidirectional streams with backpressure and
half-close support. The relay bounds frames and queues; target dialing is limited
to 5 seconds, relay rendezvous to 15 seconds, and agent handshakes to 30 seconds.
Publisher disconnects and policy revocation close its active tunnels. Graceful
agent shutdown closes listeners and sockets. Existing relay connection-age and
shutdown policies also apply; applications should tolerate reconnecting.

`proxyURLs` optionally lists fallback relays. Publishers reconnect with backoff;
connectors proactively establish the configured relay transports (including TLS)
before a local application connects. Already-ready transports are tried first,
preserving configuration order within the ready and not-ready groups. This avoids
waiting for an unreachable primary's handshake when a fallback is already ready.
Transport readiness does not guarantee that the service is published or authorized;
normal service authentication still runs for every connection. Cold startup can
still incur connection setup, and an all-unavailable relay list still incurs
handshake timeouts. Warm-up establishes transports only, not target connections.
Connectors try alternatives only before sending application bytes. Relays do not
share registry state: a provider must actually be registered on the selected
relay. Multiple independent agent instances can publish to different relays.
There is no replay or migration of an established TCP connection.

## Latency measurement

Run the repeatable local TLS/TCP echo benchmark from the repository root:

```sh
go test -run '^$' -bench BenchmarkPrivateTunnel -benchtime=2s -count=5 .
```

`Ping32` measures a 32-byte roundtrip on an established tunnel; `Echo32KiB`
measures sequential 32-KiB echo exchanges, not maximum one-way throughput.
Connection setup is excluded. Results include both agents, relay, target, real
TCP sockets and verified TLS, but no WAN distance or packet loss. Run on an idle
machine and compare repeated samples. The warm-up/fallback optimization affects
connection establishment, not the propagation delay of an established tunnel.
The wire format, chunk size, buffering, access checks and no-replay behavior are
unchanged.

Go integrations can use `harpserver.TunnelAgent.Serve`, `Publish`, or `Forward`.
The Docker image includes `/usr/local/bin/harp-tunnel`; override the default
entrypoint when running an agent. A container's loopback is its own network
namespace, so adjust target/listener networking deliberately.
