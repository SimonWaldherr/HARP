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

## Reproduce

```sh
go test -run '^$' -bench '^BenchmarkMemoryCache$' -benchmem -benchtime=200ms -count=3 .
go test -race -run '^TestMemoryCache' .
```

The eviction benchmark cycles through capacity plus one keys. The refresh
benchmark repeatedly updates one key, and the parallel hit benchmark reads a
resident response. Regression tests cover expiry ordering, refreshed deadlines,
empty keys, mixed updates/deletes/clears, and concurrent expiry and replacement.
