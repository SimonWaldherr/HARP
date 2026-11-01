# HTTP/3 regression tests

The HTTP/3 tests use a real QUIC transport and verified local TLS certificate,
with an in-process backend stream and loopback UDP. They are correctness tests,
not performance benchmarks:

- `TestHTTP3ConcurrentQueries` sends 128 concurrent QUERY requests and checks
  their individual bodies and backend reservation counters.
- `TestHTTP3CancelReleasesRequestLimit` holds one request with a one-request
  concurrency limit, checks that a second receives 503, cancels the first, and
  checks that its pending response and reservations are released and a third
  request can use the slot.
- `TestHTTP3ConcurrentQueriesWithPacketLoss` completes a handshake and then
  drops every fourth server-to-client UDP datagram. It sends 24 concurrent
  12-KiB QUERY bodies and checks exact responses, observed packet drops, and
  released backend reservations. QUIC retransmission operates normally.

These tests do not measure throughput or tail latency. The packet loss model is
one-directional and deterministic; loopback does not simulate changing network
latency, congestion, connection migration, or a production backend. Run with
`go test -race -run '^TestHTTP3' .` in an environment allowing local TCP and UDP
sockets.
