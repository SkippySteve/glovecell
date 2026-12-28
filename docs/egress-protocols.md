# Egress protocols

What the cell egress proxy does with each protocol an agent might use. Every
row is either **inspected** (each request is checked against the cell's
host, method and path rules before anything reaches the server) or
**refused** with a reason. Nothing falls back to an opaque tunnel, except an
opted-in WebSocket after its handshake (see [security.md](security.md)).

Each row has a test in `internal/proxy/conformance_test.go` that drives a real
client and server through the proxy. A change to a row changes its test in
the same commit.

| Protocol | What the proxy does | Test |
| --- | --- | --- |
| HTTPS over HTTP/1.1 | Inspected. One request per tunnel; HTTP/1.1 upstream | `TestConformanceHTTPVersions`, `TestConformanceRules` |
| HTTPS over HTTP/2 | Inspected stream by stream. Forwarded as HTTP/2 when the server offers it, otherwise HTTP/1.1 | `TestConformanceHTTPVersions`, `TestConformanceRules` |
| HTTP/2 trailers | Forwarded to HTTP/2 clients once the body ends | `TestConformanceHTTP2Trailers` |
| gRPC | Inspected like any HTTP/2 request. A rule names a method by its path, for example `POST /grpc.health.v1.Health/Check`, or a service with `/grpc.health.v1.Health/`. `te: trailers` is kept, and the status in the trailers reaches the client. Unary and streaming calls work | `TestConformanceGRPC`, `TestConformanceGRPCMethodRule` |
| Server-sent events and streamed responses | Delivered as they arrive, on both HTTP versions, within the two-minute request limit | `TestConformanceStreaming` |
| WebSocket (HTTP/1.1 upgrade) | Handshake inspected; needs a `WEBSOCKET` rule; then relayed, with limits ([security.md](security.md)) | `websocket_test.go` |
| WebSocket over HTTP/2 (RFC 8441) | Not offered (extended CONNECT stays off); clients use HTTP/1.1 | `TestConformanceNoHTTP2WebSockets` |
| HTTP/3 (QUIC) | No route: the sandbox has no UDP way out. The proxy removes `Alt-Svc` from responses, so clients don't try HTTP/3 and wait for the fallback | `TestConformanceAltSvcRemoved` |
| Plain `http://` | Refused (`405`, `connect-required`) unless a project rule sets `plainHTTP` for that exact host. Then inspected against the same method and path rules, sent to port 80 at public addresses only, never with a credential. Unencrypted to the server ([security.md](security.md#https-enforcement)) | `TestConformancePlainHTTPRefused`, `TestConformancePlainHTTPOptIn` |
| `h2c` upgrade, `CONNECT` inside a tunnel | Refused | `TestConformanceSmuggling` |
| HTTP/2 request for another host | Refused when `:authority` differs from the tunnel's host | `TestConformanceHTTP2Authority` |
| Request smuggling over HTTP/1.1 | Pipelined requests, conflicting or repeated `Content-Length` and `Transfer-Encoding`, bare line feeds, folded headers, absolute-form targets, a mismatched `Host` and encoded dot segments: the server sees at most one request, written afresh by the proxy, and never a second or refused one | `TestConformanceSmuggling` |
| Other TCP (SSH, databases, mail) | No route: the proxy accepts only `CONNECT` to allowed HTTPS ports | — |

## HTTP versions in detail

The proxy terminates TLS with a certificate from the cell's CA and offers
`h2` and `http/1.1`. The agent's choice decides the upstream protocol:

- a request that arrives over HTTP/1.1 goes upstream over HTTP/1.1;
- a request that arrives over HTTP/2 goes upstream over HTTP/2 if the server
  offers it in ALPN, and over HTTP/1.1 if not.

Both upstream paths use the same dialer, so the same address checks apply:
private and reserved addresses stay refused, and only the platform's ports
are dialled. Credentials are added per request on both paths, so HTTP/2
connection reuse never carries one request's credentials into another.
