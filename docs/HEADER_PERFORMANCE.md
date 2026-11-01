# HTTP header conversion performance

`harp.HeaderValuesFromHTTP` copies HTTP headers into the repeated Protobuf
representation used by forwarded requests and responses. It allocates the
message structs and copied value slices in batches, reducing allocation count
from one pointer slice plus two allocations per populated header to three
allocations in total. Empty input needs no allocation.

Header names, repeated value order, and empty headers retain their previous
behavior. Values are copied independently of the source. Each header's value
slice has a capped capacity, so appending cannot overwrite a neighbouring
header's values.

## Local comparison

Measured on 2026-10-15 with Go 1.27.2, darwin/arm64, Apple M2 Max, 12 logical
CPUs. Values are medians of three 200 ms runs. The baseline is the existing
working tree before batching header storage, using the same benchmark. Each
populated header has two values.

| Headers | Before ns/op | After ns/op | Before allocs/op | After allocs/op | Before B/op | After B/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 0 | 6.423 | 2.064 | 0 | 0 | 0 | 0 |
| 8 | 364.9 | 293.1 | 17 | 3 | 960 | 1,024 |
| 32 | 1,475 | 1,157 | 65 | 3 | 3,840 | 4,096 |

Conversion took approximately 20–22% less time for populated headers. Allocated
bytes increased approximately 7% because the batched allocations fall into
different allocator size classes. Retaining one returned header also retains
the backing batch; this suits the request/response lifetime of the conversion's
callers. These are helper microbenchmarks, not end-to-end proxy throughput
measurements. Results vary with hardware and workload.

## Reproduce

```sh
go test -run '^$' -bench '^BenchmarkHeaderValuesFromHTTP$' -benchmem -benchtime=200ms -count=3 ./harp
go test -race ./harp
```

Regression tests cover repeated-header round trips, mutation isolation in both
directions, append isolation, and preservation of empty headers.

## Header decoding and response writing

`harp.HTTPHeaderFromProto` copies values into shared storage and sizes its
output map up front for up to 64 entries. The map grows as needed for larger
sets of distinct names; the cap avoids large allocations for duplicate names.
Slices taken from the shared storage have their capacity limited to their own
values; populated entries with the same canonical name merge in order. The
returned map and slices remain independent of the wire message.

The proxy removes internal and hop-by-hop response headers from this fresh map
in place, clearing their values from the shared storage, then copies remaining
values into the HTTP writer in one batch. This avoids an intermediate map and
per-header allocations while keeping the writer's headers independent of the
source. Cached responses can still be served concurrently.

A shared value allocation stays alive while any of its slices is retained.
Other callers deleting entries without clearing their values, or repeated
entries that replace earlier values during decoding, can keep unused strings
alive until that allocation is released.

In a separate allocation probe on 2026-10-27, decoding 10,000 empty entries
with the same name allocated about 787,000 B with the unbounded map hint and
5,500 B with the cap. Input allocation was excluded.

Measured on 2026-10-25 with Go 1.27.3, darwin/arm64, Apple M2 Max, 12 logical
CPUs. The baseline is `ef247e3` with the same additional benchmarks. Baseline
and optimized binaries ran alternately for three 300 ms runs per case; values
below are medians. Repeated-header decoding uses two values per header. The
forwarded GET benchmark uses eight single-value response headers.

| Case | Before ns/op | After ns/op | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Decode 32 legacy headers | 3,591 | 1,582 | 5,816 | 3,288 | 41 | 5 |
| Decode 32 repeated headers | 4,435 | 1,535 | 6,840 | 3,928 | 73 | 5 |
| Forwarded GET | 7,955 | 7,533 | 8,712 | 8,184 | 114 | 89 |
| Cached GET | 4,213 | 4,098 | 4,515 | 4,098 | 59 | 55 |
| Parallel cached GET | 2,950 | 3,040 | 4,516 | 4,100 | 59 | 55 |
| Parallel cached HEAD | 2,946 | 2,828 | 4,468 | 4,052 | 58 | 54 |

Forwarded GET allocates approximately 22% fewer objects. Empty decoding still
uses 48 B/op and one allocation. Full-handler timing changes are small and
include a parallel GET regression in this run; the consistent improvement is
lower allocation pressure. These benchmarks include handler and `httptest`
recorder costs, excluding network transport, gRPC encoding, and backend work.

```sh
go test -run '^$' -bench '^BenchmarkHTTPHeaderFromProto$' -benchmem -benchtime=300ms -count=3 ./harp
go test -run '^$' -bench '^BenchmarkHTTPHandler(CacheHit|CacheHitParallel|Forwarded)$' -benchmem -benchtime=300ms -count=3 .
make test-race-all
```

Regression tests cover mixed-case duplicate names, empty headers, repeated
cookies, append isolation, transport-header removal, and concurrent response
writes without mutating the wire message or cached values.

## Forwarded-header prefix checks

On an Apple M2 Max with Go 1.27.3, two 200 ms runs of the in-process
`BenchmarkHTTPHandlerForwarded` measured 104 to 102 allocations per GET and
108 to 106 per 64-KiB UTF-8 POST after replacing lowercase copies in the
untrusted forwarding-header prefix check. The same change includes a lazily
allocated burst queue for streaming responses. GET allocated approximately
8,238–8,244 before and 8,230–8,235 bytes per operation afterward. These short
microbenchmarks do not establish a production latency or throughput change.

## Buffered backend responses

For responses without trailers, the backend now reads the recorder's headers
directly while building the wire message. Trailer-bearing responses still use a
separate map. On the same machine with Go 1.27.3, three 300 ms runs of
`BenchmarkBackendBufferedResponse` with a 1-KiB body measured 39 to 35
allocations and 5,029 to 4,548 bytes per operation in the serial case. The
benchmark is in-process and excludes network transport; timings varied across
runs, so these measurements should not be treated as production latency.
