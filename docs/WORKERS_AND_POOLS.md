# Workers and response pools

## Bounded request workers

The gateway and both Go backend helpers can reuse a fixed number of request workers instead
of starting a goroutine for every request. Add this to the gateway configuration:

```json
{
  "workers": {
    "count": 32,
    "queueSize": 64
  }
}
```

This accepts at most 96 requests on a connection: up to 32 running handlers and
64 additional waiting requests. Further requests receive HTTP 503 with
`Cache-Control: no-store`; the updated proxy does not cache 503 responses.
Admission does not wait for a free worker, so lease acknowledgements and
WebSocket control frames can still be received while request workers are busy.
Responses retain the existing per-stream send lock and gRPC flow control.

Omitting `workers` or setting it to `null` preserves the existing goroutine per
request behavior. `workers: {}` selects 64 workers with no additional backlog.
Count zero uses this default; negative values and overflowing capacities are
rejected before connecting. Limits apply independently to each SDK connection.

Go integrations use the same options on `BackendServer` and `RemoteHelper`:

```go
backend := &harpserver.BackendServer{
    // ProxyURL, Domain, Routes, TLS and registration settings ...
    Workers: &harpserver.WorkerOptions{Count: 32, QueueSize: 64},
}
```

SSE, streaming handlers, and WebSocket sessions occupy workers for their whole
lifetime. Allow enough capacity for these sessions or use a separate gateway
for long-lived services. Queued requests retain their bodies, so a short queue
and appropriate proxy request-size limits help control memory use.

When using [service leases](SERVICES.md), set `registration.maxInflight` no higher
than the sum of worker count and queue size if the proxy should avoid sending
requests beyond the local capacity. The local worker limit also works without
service protocol negotiation. Upgrade the proxy along with the SDK when caching
is enabled, so a temporary overload response is not retained by an older proxy.

On connection shutdown, queued requests are discarded and running handlers
receive a cancelled request context. Custom handlers must honor cancellation;
a handler that ignores it can outlive the connection. The next connection gets
a new worker pool.

## Response and connection storage

Buffered `BackendServer` responses reuse response recorders through `sync.Pool`.
Header state, status, and body length are reset between requests. Buffers larger
than 64 KiB and header maps with more than 64 entries are discarded instead of
being retained in the pool. Wire messages own their copied headers and bodies,
so reusing a recorder does not change an already sent response. Streaming and
WebSocket responses continue to use their dedicated writers.

Removed backend references are cleared from the backing arrays of HTTP and
private tunnel connection pools. In particular, retained offline HTTP service
resources no longer keep disconnected stream objects alive through unused
slice slots.

## Allocation measurements

Measured on 2026-10-24 with Go 1.27.3, darwin/arm64, Apple M2 Max, 12 logical
CPUs. Values are medians of three 500 ms runs. The baseline uses the same handler
with a fresh response recorder for each request; the new version pools it.

| Response | Dispatch | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | --- | ---: | ---: | ---: | ---: |
| 1 KiB | Serial | 5,448 | 3,955 | 28 | 23 |
| 1 KiB | Parallel | 5,448 | 3,959 | 28 | 23 |
| 64 KiB | Serial | 198,985 | 133,779 | 28 | 23 |
| 64 KiB | Parallel | 198,986 | 134,132 | 28 | 23 |

The benchmark invokes the buffered handler with repeated response headers and
a shared send mutex. It excludes network transport and Protobuf encoding. Each
64-KiB response allocates approximately 33% fewer bytes. Timing varied widely
on this host, so these results establish allocation savings rather than a
general latency or throughput improvement. `sync.Pool` may drop retained objects
during garbage collection; cold requests can allocate a new recorder.

```sh
go test -run '^$' -bench '^BenchmarkBackendBufferedResponse$' -benchmem -benchtime=500ms -count=3 ./harpserver
go test -race -run '^Test(Worker|Workers|ResponseRecorderReset|PooledResponse)' -count=25 ./harpserver
make test-race-all
make vet-all build
```

Tests cover admission and queue limits, worker reuse, shutdown, lease renewal
under overload, response ownership, retained buffer sizes, connection removal,
and recovery after an uncached 503 response.

## RemoteHelper response bodies

For valid UTF-8, `RemoteHelper` reuses its existing response string for the
legacy field and copies it once into the binary field. Invalid UTF-8 still uses
only the binary field. A returned substring can retain its larger backing string
for as long as the message remains in use. A local handler benchmark on
2026-10-27 with Go 1.27.3 on an Apple M2 Max measured 131,947 to 66,408 B/op
for a 64-KiB UTF-8 body, with allocations falling from 11 to 10. The median is
from three 300-ms runs; network transport and Protobuf encoding are excluded.
Timing varied widely.

```sh
go test -run '^$' -bench '^BenchmarkRemoteHelperSendResponse$' -benchmem -benchtime=300ms -count=3 ./harpserver
```
