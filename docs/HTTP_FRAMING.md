# HTTP request framing

HARP's public HTTP server uses Go's `net/http` parser before the proxy handler
runs. The parser decides request boundaries and removes framing it consumes;
the handler cannot inspect original wire fields that the parser has normalized.
The HTTP bridge sends the resulting body and end-to-end headers, rather than
replaying HTTP/1 transfer encoding. Gateway upstream requests are framed again
by Go's HTTP transport.

Regression tests in `proxy_smuggling_test.go` exercise actual HTTP/1.1 sockets:
conflicting Content-Length values and unsupported transfer codings are rejected,
and a request containing both chunked Transfer-Encoding and Content-Length is
parsed as chunked, with the conflicting length removed before the backend sees
it. They also send an HTTP/2 frame whose content exceeds its declared length,
which must not reach the backend. A gateway test checks HTTP/2-to-HTTP/1 request
boundaries with HTTP-looking bytes inside a request body.

These checks do not prove that every upstream edge or intermediary interprets
every malformed message identically. Deployments using a separate HTTP edge
should reject ambiguous request framing there and keep the edge and Go runtime
updated. The edge and HARP must not disagree about request boundaries on a
shared HTTP/1 connection.
