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

Requests and non-streaming responses are still buffered and subject to HARP's
request limits and gRPC message-size limits. Streaming responses use small
chunks, but this does not add streaming uploads. HTTP trailers and native gRPC
RPC semantics are not carried by the HTTP bridge; `h2c` denotes the upstream
HTTP transport and `protobuf` denotes a payload MIME type. For native gRPC,
SSH, database wire protocols, or other TCP services, use the existing
[private TCP tunnels](PRIVATE_TUNNELS.md). UDP protocols are not supported.

## Example

Start from [gateway-interfaces.json](../cmd/harp-gateway/gateway-interfaces.json),
change the relay address, key, and local service addresses, then run:

```sh
go run ./cmd/harp-gateway -config cmd/harp-gateway/gateway-interfaces.json
```

Each service registers independently. The example does not start local upstream
servers; run the corresponding services before sending requests to their routes.
