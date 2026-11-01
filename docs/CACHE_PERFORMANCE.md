# Memory cache performance

The memory cache evicts the response with the earliest expiry when a new key
arrives at capacity. An indexed min-heap replaces the previous full-map scan,
reducing eviction from O(n) to O(log n) while keeping cache hits O(1) under a
shared read lock. Refreshing an existing key updates its expiry without evicting
another response. Reads do not extend TTL or change eviction priority.

Each entry has one heap slot and an index for updates and removals. Expiry
metadata stays bounded by the number of cached entries, including after repeated
refreshes. At capacity, eviction reuses the removed entry's storage. The tradeoff
is extra metadata and an allocation when initially inserting an entry; steady
eviction, refreshes, and hits allocate no additional memory in these benchmarks.

## Local comparison

Measured on 2026-09-11 with Go 1.27.1, darwin/arm64, Apple M2 Max, 12 logical
CPUs. The baseline is the existing working tree immediately before this cache
change. Values are medians of three 200 ms runs using the same benchmark.

| Full-cache insertion with eviction | Before | After | Speedup |
| --- | ---: | ---: | ---: |
| 100 entries | 4,040 ns/op | 168.5 ns/op | 24× |
| 1,000 entries | 40,098 ns/op | 185.5 ns/op | 216× |
| 10,000 entries | 391,851 ns/op | 225.7 ns/op | 1,736× |

All eviction cases report 0 B/op and 0 allocs/op after warm-up. Parallel hits at
1,000 entries measured 144.3 ns/op before and 142.9 ns/op after. Repeated refreshes
of one key measured 59.81 ns/op before and 65.26 ns/op after; the old code could
incorrectly remove another entry on the first refresh and then run below capacity.

These are cache microbenchmarks, not end-to-end HTTP throughput measurements.
Results vary with hardware, concurrency, and workload.

## Avoiding work on cached and bodyless responses

The HTTP handler now builds repeated Protobuf request headers and an internal
backend request ID only when forwarding is necessary. Cache hits still perform
route authentication and preserve the client-facing request ID. WebSocket
upgrades continue to bypass the HTTP cache and retain their wire headers.

HEAD, 204, and 304 responses no longer convert a legacy string body into bytes
that will never be written. HEAD computes Content-Length directly from the
selected body representation, including an explicitly empty binary body, and
preserves an explicit Content-Length. This applies to cached and forwarded
responses.

The following comparison uses the same machine and Go version as above, with
three 300 ms runs. Its baseline is `da72e0b` plus the existing uncommitted service,
identity, and tunnel changes, immediately before the HTTP path optimization.

| Workload | Before (median) | After (median) | Allocation change |
| --- | ---: | ---: | --- |
| Authenticated cached GET | 5,037 ns/op | 4,251 ns/op | 86 → 65 allocs/op; 5,619 → 4,594 B/op |
| Authenticated cached HEAD | 5,115 ns/op | 4,415 ns/op | 86 → 64 allocs/op; 5,587 → 4,546 B/op |
| Cached legacy HEAD, 1 MiB body | 83,244 ns/op | 725.7 ns/op | approximately 1,050,077 → 1,496 B/op |

The first two benchmarks exercise the HTTP handler with an in-process request
and recorder, a registered backend, and a warm cache. They include route Basic
Auth and generation of a public request ID, but exclude network transport. The
third isolates writing a cached HEAD response in the legacy protocol format.

## Forwarding and header filtering

The handler includes a request body in the cache key only for an eligible cache
lookup. POST requests and requests with caching disabled avoid this work; the
binary body and valid UTF-8 legacy body are still forwarded. HEAD cache lookups
continue to use an empty body. The legacy response header map is built only when
saving a response to the cache.

Hop-by-hop header checks use case-insensitive comparisons without allocating
lowercase names. Filtering only lowercases names for custom Connection tokens
when such tokens exist. Internal stream headers and Connection-nominated headers
are still removed, and WebSocket upgrade handling retains its existing behavior.

Measured on 2026-10-15 with Go 1.27.2, darwin/arm64, Apple M2 Max, 12 logical
CPUs. Values are medians of three 300 ms runs. The baseline includes the batched
Protobuf header conversion, immediately before these forwarding changes.

| Workload | Before ns/op | After ns/op | Before allocs/op | After allocs/op | Before B/op | After B/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Forwarded GET, cache disabled | 9,457 | 8,312 | 138 | 114 | 9,678 | 8,710 |
| Forwarded POST, UTF-8 64 KiB | 37,872 | 27,593 | 143 | 118 | 206,516 | 139,960 |
| Forwarded POST, binary 64 KiB | 27,988 | 18,540 | 142 | 117 | 140,926 | 74,364 |
| Cached GET | 4,700 | 4,559 | 65 | 59 | 4,594 | 4,514 |
| Cached HEAD | 4,714 | 4,581 | 64 | 58 | 4,546 | 4,466 |

The forwarding benchmark uses an authenticated route, an in-process backend
stream, eight response headers, and an HTTP recorder. It excludes gRPC encoding
and network transport. POST measurements disable caching and recreate the body
reader for each request. The binary payload is invalid UTF-8, so the legacy
string field stays empty. These results do not establish end-to-end throughput.

## Cache keys and admission

Cache keys include the request host and every value of each forwarded header,
except the operational headers listed in the [production guide](PRODUCTION.md#caching).
Values retain their order, and length-prefixed fields distinguish different
header and body combinations. The versioned format prevents entries created by
older versions from being reused under the new rules.

Only eligible non-streaming 200 responses are stored. Requests with cookies,
forwarded authorization, conditional or range headers, or cache directives
other than `only-if-cached` bypass the cache. Response privacy and freshness
directives, cookies, and `Vary` on excluded fields prevent storage. Cached
responses keep the current edge request ID and add this proxy's `Via` value once.
The production guide describes the remaining freshness limitations.

On 2026-10-31 with Go 1.27.3 on an Apple M2 Max, an in-process benchmark hashing
a 64-KiB GET body allocated 73,792 B/op and two objects before hashing the body
separately, and 64 B/op and one object afterward. This comparison isolates the
new key format before and after that optimization; it excludes body reading,
network traffic, and backend execution. Timings varied widely.

In the same environment, alternating three 300-ms runs of the existing handler
benchmarks measured cached GET at 4,099 to 3,482 B/op (55 to 54 allocations)
and forwarded GET at 8,187 to 7,035 B/op (89 to 86 allocations). The newer
version also performs additional admission checks. Timing varied substantially,
so these results do not establish an end-to-end throughput change.

## Reusing legacy response text

When a cacheable response's legacy string matches its binary body and is valid
UTF-8, the cache reuses the immutable string. The cached byte slice remains an
independent copy. Binary or mismatched representations still use the byte field
as the source of truth. Reusing a substring can retain its larger backing string
for as long as the cached entry remains alive.

Measured on 2026-10-31 with Go 1.27.3, darwin/arm64, Apple M2 Max, 12 logical
CPUs. Values are medians of three alternating 300-ms runs, using `44ba931` with
the same additional benchmark as the baseline. Each iteration simulates a cache
miss using an in-process backend and recorder; the test cache retains the last
response. Network transport, Protobuf encoding, and real cache eviction are not
included.

| Response | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: |
| UTF-8, 1 KiB | 8,488 | 7,471 | 83 | 82 |
| UTF-8, 64 KiB | 202,039 | 136,574 | 83 | 82 |
| Binary, 64 KiB | 136,565 | 136,590 | 82 | 82 |

The 64-KiB UTF-8 case allocates about 32% fewer bytes in this benchmark. Timing
varied substantially, including for the unchanged binary case, so these results
do not establish a general latency or throughput improvement.

## Disk cache monitoring and concurrent replacement

`DiskCache.Size` counts `.json` directory entries in bounded batches without
collecting and sorting all names. `Clear` reads the directory literally, so
paths containing glob metacharacters such as `[` are handled correctly.

An expired or malformed read can overlap an atomic replacement of the same
cache file. Before removing the old entry, the cache now rechecks that the
regular file still has the same content. This check and the final rename use
one of 64 path-sharded locks, so a stale read cannot delete a replacement made
by the same `DiskCache` instance. This synchronization does not extend to
separate cache instances or processes sharing a directory. Valid cache hits do
not take these locks; unrelated keys can share a shard.

Measured on 2026-10-27 with Go 1.27.3, darwin/arm64, Apple M2 Max, 12 logical
CPUs. Each case counts empty `.json` entries in a temporary local directory;
creating and removing the entries is outside the timed section. Values are
medians of three 300 ms runs on the same machine.

| Entries | Before ns/op | After ns/op | Before B/op | After B/op | Before allocs/op | After allocs/op |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1,000 | 1,324,966 | 611,210 | 200,219 | 59,322 | 2,031 | 1,050 |
| 10,000 | 13,072,367 | 5,554,275 | 2,613,837 | 572,095 | 20,045 | 10,442 |

These measurements cover the size query used by monitoring, not end-to-end
request throughput. A separate parallel-write benchmark used 12 workers and
1-KiB responses with both shared and distinct keys. It retained 18 allocs/op;
filesystem timings varied substantially, so it does not establish a throughput
change from the synchronization.

## Reproduce

```sh
go test -run '^$' -bench '^BenchmarkMemoryCache$' -benchmem -benchtime=200ms -count=3 .
go test -race -run '^TestMemoryCache' .
go test -run '^$' -bench 'Benchmark(HTTPHandlerCacheHit|CachedLegacyHEAD)$' -benchmem -benchtime=300ms -count=3 .
go test -run '^$' -bench '^BenchmarkHTTPHandlerForwarded$' -benchmem -benchtime=300ms -count=3 .
go test -run '^$' -bench '^BenchmarkDiskCache(Size|SetParallel)$' -benchmem -benchtime=300ms -count=3 .
go test -race -run '^TestDiskCache' .
go test -run '^$' -bench '^BenchmarkGetCacheKeyWithBody$' -benchmem -benchtime=300ms -count=3 .
go test -run '^$' -bench '^BenchmarkHTTPHandlerCacheFill$' -benchmem -benchtime=300ms -count=3 .
```

The eviction benchmark cycles through capacity plus one keys. The refresh
benchmark repeatedly updates one key, and the parallel hit benchmark reads a
resident response. Regression tests cover expiry ordering, refreshed deadlines,
empty keys, mixed updates/deletes/clears, and concurrent expiry and replacement.
