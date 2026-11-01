# Streaming response allocations

The Go backend sends streaming chunks as bytes and copies the byte payload once
for the wire message. Valid UTF-8 is also retained in the legacy string field;
binary chunks leave that field empty. The response owns both representations,
so a handler can reuse its write buffer after `Write` returns.

On an Apple M2 Max with Go 1.27.3, three 300 ms runs of the in-process
`BenchmarkBackendStreamingResponse` measured the following allocations:

| Chunk | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: |
| UTF-8, 1 KiB | 5,672 | 4,648 | 32 | 31 |
| UTF-8, 64 KiB | 199,210 | 133,673 | 32 | 31 |
| Binary, 64 KiB | 133,673 | 68,136–68,137 | 31 | 30 |

These tests use an in-process stream stub and exclude serialization and network
transport. Timings varied substantially between runs and do not establish a
production latency or throughput improvement.

```sh
go test -run '^$' -bench '^BenchmarkBackendStreamingResponse$' -benchmem -benchtime=300ms -count=3 ./harpserver
```
