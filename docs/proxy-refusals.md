# Proxy refusals

When the cell egress proxy answers a request itself instead of passing it to
the server, it says why, in a form both people and agents can read. An agent
that hits a refusal learns whether to ask for access, change the request or
stop retrying, without guessing from a bare `403`.

Every response the proxy writes itself has:

- a `Proxy-Status` header ([RFC 9209](https://www.rfc-editor.org/rfc/rfc9209)):
  the proxy name, an RFC 9209 error type, and the reason code in `details`:

  ```
  Proxy-Status: glovecell; error=http_request_denied; details="path-not-allowed"
  ```

- a plain-text body of two lines: a short message with the reason code in
  brackets, then one line of guidance:

  ```
  request denied (path-not-allowed)
  Rules allow this method on this host, but not this path. Ask the operator for it: name the host, method and path prefix, and say why the task needs it.
  ```

The proxy never echoes the request (host, path, query or headers) in a
refusal, and never lists the project's rules. The reason says which part of a
rule is missing (no rule for the host, the method, or the path) so the agent
can ask for the smallest change; an agent could find the same out by trying
requests.

A response that came from the server carries no `Proxy-Status` from the
proxy. Brokered GitHub requests keep their GitHub-style JSON errors, which
`gh` and `git` print ([GitHub brokering](design/github-brokering.md)).

For a refused `CONNECT`, most clients show only the status (for example
`curl: (56) CONNECT tunnel failed, response 403`); `curl -v` shows the header.

## Reason codes

The codes are stable: tools may match on them. A new code is added to this
table in the same change (`TestRefusalReasonsDocumented` checks it).

| Reason | Error type | Status | When |
| --- | --- | --- | --- |
| `no-rule-for-host` | `http_request_denied` | 403 | No project rule, platform allow, grant or provider names the host. |
| `method-not-allowed` | `http_request_denied` | 403 | Rules name the host, but none allows the method. Also a non-POST to a vendor telemetry endpoint. |
| `path-not-allowed` | `http_request_denied` | 403 | Rules allow the method on the host, but no path prefix matches. |
| `provider-route-not-allowed` | `http_request_denied` | 403 | The host is reached through a brokered or API-key provider, and the request is outside that provider's routes. |
| `unsafe-path` | `http_request_denied` | 403 | The path has a dot segment, `//`, a backslash or a NUL byte. No rule can allow it. |
| `platform-denied` | `destination_ip_prohibited` | 403 | The platform refuses the host for every cell. |
| `vendor-telemetry-off` | `http_request_denied` | 403 | A vendor telemetry endpoint, and the project has telemetry off. The agent works without it. |
| `port-not-allowed` | `http_request_denied` | 403 | `CONNECT` to a port the platform does not open (443 by default). |
| `malformed-request` | `http_request_error` | 403 | Another host in `Host` or `:authority`, an absolute or percent-encoded target, `CONNECT` inside a tunnel, a protocol switch, or an unreadable `CONNECT` target. |
| `invalid-headers` | `http_request_error` | 431 | Request headers could not be read or exceed 32 KiB. |
| `request-too-large` | `http_request_error` | 413 | The request body is over 128 MiB. |
| `connect-required` | `http_request_error` | 405 | A plain `http://` request to a host no `plainHTTP` rule names, or any other method but `CONNECT` to the proxy itself. |
| `websocket-not-allowed` | `http_request_denied` | 403 | A WebSocket handshake without a `WEBSOCKET` rule, to a host where the proxy adds credentials, or malformed ([security](security.md#https-enforcement)). |
| `websocket-limit` | `connection_limit_reached` | 503 | The cell already has the maximum number of open WebSockets. |
| `upstream-declined-upgrade` | `http_upgrade_failed` | 502 | The server did not complete the WebSocket handshake. |
| `download-grant-refused` | `http_request_denied` | 403 | A download grant that does not match, or was used, revoked or expired. The message adds the grant check that failed. |
| `download-grant-needs-http1` | `http_request_denied` | 403 | A download grant sent over HTTP/2. |
| `download-too-large` | `http_response_body_size` | 413 | The file is larger than the approved size. |
| `git-read-only` | `http_request_denied` | 403 | A private repository request other than `git fetch` or `git clone`. |
| `provider-grant-unavailable` | `http_request_denied` | 403 | The cell's provider connection expired, was revoked or is unavailable. |
| `credentials-unavailable` | `proxy_configuration_error` | 403 or 503 | The credential the proxy adds is missing, not granted to this cell, or its backend is down ([security](security.md#credentials-the-proxy-injects)). |
| `proxy-busy` | `connection_limit_reached` | 503 | The proxy has too many open tunnels. Retry shortly. |
| `proxy-recovery` | `proxy_internal_error` | 503 | The proxy is in recovery and refuses all traffic until it is healthy ([removal and recovery](security.md#removal-and-recovery)). |
| `inspection-unavailable` | `proxy_internal_error` | 503 | The proxy could not set up inspection for the host. |
| `upstream-unavailable` | `destination_unavailable` | 502 | The server could not be reached or did not answer in time. |
| `response-not-inspected` | `proxy_internal_error` | 502 | An API provider's response could not be checked for the real key, so it was withheld. |
| `plain-http-no-credentials` | `http_request_denied` | 403 | A plain `http://` request to a host where the proxy adds credentials, or carrying a cell's provider stand-in token ([security](security.md#https-enforcement)). |
| `override-header-not-allowed` | `http_request_denied` | 403 | The request carries `X-Original-URL` or `X-Rewrite-URL`, or a method override (`X-HTTP-Method-Override`, `X-HTTP-Method`, `X-Method-Override`) that is not one method the rules also allow on that path ([security](security.md#https-enforcement)). |
