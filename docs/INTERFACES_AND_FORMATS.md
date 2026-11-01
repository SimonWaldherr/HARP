# Interfaces and formats

HARP forwards HTTP payloads without decoding or converting them. The gateway
uses `BackendServer` and Go's `httputil.ReverseProxy`, so ordinary responses and
streaming responses retain binary bytes and repeated headers such as `Set-Cookie`.
Upstream redirects are returned to the client, including their original Location;
the gateway does not follow them or rewrite application URLs. Encoded path
separators and query strings are preserved, and configured upstream query
parameters are combined with client parameters.

## Gateway interfaces

| Interface | Configuration | Behavior |
| --- | --- | --- |
| HTTP/1.1 | `"upstream": "http://127.0.0.1:8080"` | Ordinary HTTP services, REST APIs, GraphQL, SOAP, and webhooks |
| HTTPS / HTTP/2 | `"upstream": "https://service.example"` | Verified TLS; HTTP/2 negotiation when offered by the upstream |
| Cleartext HTTP/2 | `"upstream": "h2c://127.0.0.1:8081"` | HTTP/2 prior knowledge; no HTTP/1.1 upgrade or fallback |
| WebSocket | `"upstream": "ws://127.0.0.1:9000"` | Full duplex upgrade tunnel; also works on an `http` upstream |
| Secure WebSocket | `"upstream": "wss://service.example"` | TLS-protected upgrade tunnel; also works on an `https` upstream |
| Unix socket | `"upstream": "http://localhost", "unixSocket": "/run/service.sock"` | HTTP or WebSockets over a local Unix socket; upstream URL supplies Host and base path |

`upstreamHost` overrides the HTTP Host header for virtual hosts. It does not
change TLS certificate verification or SNI: those use the upstream URL host.
Existing `addHeaders` can inject credentials; `Host` in that map takes precedence
over `upstreamHost`. Upstream URLs with embedded credentials are rejected; use
an Authorization header instead.

The gateway checks route paths, upstream schemes, stream presets, header syntax,
duplicate routes, and nonnegative timeouts before registration. The shared HTTP
transport retains the existing connection-pool settings. Unix services get
separate pools; h2c uses its own HTTP/2 transport.

Ordinary requests default to a 30-second gateway timeout. Streaming services and
WebSocket upgrades have no gateway timeout when `timeoutSeconds` is zero; a
positive value limits the entire request or connection. Proxy-side stream idle
timeouts and HTTP server timeouts still apply independently.

## Payload formats

JSON, XML/SOAP, CSV/TSV, URL-encoded forms, multipart form uploads, CBOR,
MessagePack, Protobuf messages, images, archives, and arbitrary binary HTTP
bodies are passed through. Content-Type and Content-Encoding are preserved;
the gateway does not automatically decompress responses. HTTP methods are
forwarded, including methods used by WebDAV such as PROPFIND and MKCOL.
Application-specific routing, WebDAV Destination URLs, and GraphQL/SOAP behavior
remain the upstream application's responsibility.

Set `streaming: true` for incremental forwarding, or select `streamingType` to
enable streaming and supply a default MIME type:

| Preset | Default Content-Type |
| --- | --- |
| `chunked` | None; supplied by the upstream |
| `sse` | `text/event-stream` |
| `ndjson` / `jsonl` | `application/x-ndjson` |
| `text` | `text/plain; charset=utf-8` |
| `json-seq` | `application/json-seq` |
| `csv` | `text/csv; charset=utf-8` |
| `tsv` | `text/tab-separated-values; charset=utf-8` |
| `xml` | `application/xml` |
| `binary` | `application/octet-stream` |
| `cbor` | `application/cbor` |
| `cbor-seq` | `application/cbor-seq` |
| `msgpack` / `messagepack` | `application/msgpack` |
| `protobuf` | `application/protobuf` |

These MIME types can also be used as `streamingType` aliases without parameters.
`text/xml`, `application/x-msgpack`, and `application/x-protobuf` are accepted
as aliases. Values are case-insensitive. An existing upstream Content-Type
always takes precedence, including multipart boundaries and charset parameters.
SSE also defaults Cache-Control to `no-cache` and X-Accel-Buffering to `no`.

Presets set metadata only. The upstream supplies JSON sequence separators,
CSV quoting, Protobuf message framing, and all other format details. A transport
chunk is not necessarily a complete record, UTF-8 character, or message.

Go integrations can use the same presets with `harpserver.RouteConfig.StreamType`
or `RemoteHelper.RegisterStreamType`. `harp.ParseStreamType` validates presets;
`harp.NormalizeStreamType` preserves the SDK's historical fallback to `chunked`
for unknown values. The gateway rejects unknown values to catch config typos.

## Limits and compatibility

The existing protobuf byte fields carry binary payloads. Deprecated body string
fields are populated only when a payload or chunk is valid UTF-8, because
protobuf rejects invalid UTF-8 in strings. Update both proxy and backend for
binary transfers; old peers that only read the string field cannot receive
arbitrary binary data. No protobuf schema change is required for this extension.

Requests are buffered by default. With `enableStreamingUploads: true`, eligible
request bodies are forwarded in 32-KiB chunks when the backend advertises upload
support and the HTTP response writer supports read deadlines. GET, HEAD, QUERY,
WebSocket requests, unsupported writers, and older backends retain buffering.
The proxy enforces `maxRequestBodySize` throughout the upload and applies the
configured request timeout as a read deadline. Streaming uploads are not cached
or retried. The backend may process partial content before the proxy discovers a
truncated or oversized body; enable this only for handlers designed to discard
partial work on read errors. Early backend responses stop the upload. HTTP/2 and
HTTP/3 trailers that were not announced before the body are rejected on the
streaming path, because an upstream may already have sent its request headers.
For operations that must commit only complete uploads, keep buffering enabled or
have the backend stage data and commit it only after a successful end of body.

Non-streaming responses remain buffered and subject to gRPC message-size limits.
HTTP request and response trailers are carried across the bridge by updated
proxy and backend peers, including streaming responses. Trailer-bearing requests
and responses bypass the cache. Updated
proxies reject request trailers if the selected backend did not advertise
support. An older proxy can silently discard request or response trailers, so
upgrade the proxy and both endpoints before relying on trailer-based integrity
checks. The SDK's `go.mod` pins the protocol revision containing these fields;
the root project and demos use the same revision. Local integration can be
checked with `scripts/check-module-compatibility.sh`, which builds an external
consumer against the pinned Git revision. Go ignores the SDK's local `replace`
directive in downstream projects. Before distributing the updated SDK,
publish both the pinned protocol commit and an SDK revision containing the
updated dependency. A local commit alone is not available through Go's module
proxy. Native gRPC RPC semantics are not carried by the HTTP bridge; `h2c` denotes the upstream
HTTP transport and `protobuf` denotes a payload MIME type. For native gRPC,
SSH, database wire protocols, or other TCP services, use the existing
[private TCP tunnels](PRIVATE_TUNNELS.md). UDP protocols are not supported.

End-to-end headers and trailers such as `Content-Digest` are forwarded, but HARP
does not validate or generate their values. HTTP Message Signatures can also
fail verification if they cover fields changed by a proxy, such as `Host` or
`Forwarded`; configure the endpoints' signature policy with those changes in
mind.

Response chunks are buffered per request; an additional queue of up to 32 frames
and 8 MiB is created only when a stream temporarily outpaces its client. If a
client falls behind and fills either queue limit, HARP aborts that response rather than blocking the shared backend
receiver. A partially sent HTTP response is terminated; clients should treat it
as incomplete. A full WebSocket buffer closes that tunnel. Write failures also
end the handler promptly. Responses do not currently have per-request flow
control, so sustained bursts can trigger this limit even for active clients.

## Example

Start from [gateway-interfaces.json](../cmd/harp-gateway/gateway-interfaces.json),
change the relay address, key, and local service addresses, then run:

```sh
go run ./cmd/harp-gateway -config cmd/harp-gateway/gateway-interfaces.json
```

Each service registers independently. The example does not start local upstream
servers; run the corresponding services before sending requests to their routes.
