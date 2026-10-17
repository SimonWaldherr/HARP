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
