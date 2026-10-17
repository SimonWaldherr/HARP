# Concurrent request performance

HTTP requests using `round_robin`, `first`, or `weighted_round_robin` no longer
take the global backend reservation mutex. Selection and reservation happen
while holding a routing read lock. Unlimited backends use an atomic increment;
limited backends claim capacity with compare-and-swap and reselect if another
request claimed the slot first. The counter belongs to the connection, so a
backend's `maxInflight` applies across all its registered routes.

Parallel routing readers choose one of 32 padded read-lock shards. This avoids
updating a single shared reader counter for every request. Registry writers take
the monitoring lock and every routing shard before changing pools or indices.
Registration, disconnection, and monitoring therefore retain a consistent view.
The tradeoff is a few KiB of fixed lock storage and additional lock operations
for registry writes, which are less frequent than request lookups.

`least_connections` and `weighted_least_connections` retain serialized selection
and reservation to preserve the least-loaded choice. Weighted round-robin also
retains its per-pool lock for the smooth-weight calculation. Request processing
and network I/O run outside reservation locks. Existing per-stream send locks
remain necessary for concurrent gRPC sends.

## Measurements

Measured on 2026-10-17 with Go 1.27.2, darwin/arm64, Apple M2 Max, 12 logical
CPUs. The baseline is the existing working tree before these concurrency
changes, including the earlier header and body-copy optimizations. Values are
medians of three 300 ms runs with the same benchmark and GOMAXPROCS settings.

Each route has four healthy, unlimited replicas. `RunParallel` uses one worker
per configured logical processor. With 32 registered routes, workers use
different routes; with one route, they share the same pool. Each iteration
matches a route, reserves a backend, and immediately releases the reservation.
All cases allocate 0 B/op and 0 allocs/op.

| Strategy | Routes | GOMAXPROCS | Before ns/op | After ns/op |
| --- | ---: | ---: | ---: | ---: |
| Round-robin | 1 | 1 | 126.9 | 123.6 |
| Round-robin | 1 | 4 | 184.4 | 104.9 |
| Round-robin | 1 | 12 | 192.4 | 96.01 |
| Round-robin | 32 | 1 | 124.9 | 125.5 |
| Round-robin | 32 | 4 | 191.7 | 46.59 |
| Round-robin | 32 | 12 | 209.3 | 30.68 |
| Least connections | 1 | 1 | 126.4 | 127.0 |
| Least connections | 1 | 4 | 188.3 | 187.2 |
| Least connections | 1 | 12 | 192.5 | 223.4 |
| Least connections | 32 | 1 | 125.5 | 125.4 |
| Least connections | 32 | 4 | 190.7 | 176.8 |
| Least connections | 32 | 12 | 242.6 | 209.0 |

Round-robin reservation throughput improved approximately 2x for one shared
route and 6.8x for separate routes with 12 workers. These are routing and
reservation microbenchmarks, excluding HTTP body handling, gRPC encoding,
network transport, and backend execution. They do not establish end-to-end
HTTP throughput. Results vary with hardware, scheduling, and workload.

The serialized least-connections path does not gain parallel scalability.
Its one-route, 12-worker result was slower in this comparison; no performance
improvement is claimed for either least-connections strategy.

## Verification and reproduction

```sh
go test -run '^$' -bench '^BenchmarkBackendReservationParallel$' -benchmem -benchtime=300ms -count=3 -cpu=1,4,12 .
go test -race -run '^Test(BackendRegistryReadersAndWriters|Reservations|ConcurrentLeastLoaded|ConcurrentReservationsRespectCapacity)' -count=10 .
make test-race-all
make vet-all build
```

Regression tests exercise all five strategies, shared connection limits across
eight routes, legacy and indexed route matching, concurrent capacity release,
replica registration/disconnection, balanced least-loaded reservations, and
exclusion between routing readers, monitoring readers, and registry writers.
CI runs all workspace tests with the race detector.
