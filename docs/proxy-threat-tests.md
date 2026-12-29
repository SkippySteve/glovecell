# Proxy threat tests

An egress proxy that inspects HTTPS can still be talked into sending
something its rules do not allow: through a side door in the protocol, a
header the server reads differently, a DNS lookup made too early, or a
long-lived stream nobody checks again. This page lists those weakness
classes, what the cell proxy does about each, and the test that holds it to
that. When a row changes, its test changes in the same commit.

Each new proxy feature (approvals, learning, TLS pass-through, LAN and TCP
grants, package rules, WebSocket over HTTP/2) lands with the rows marked
"with the feature" below as tests before the feature is switched on.

## Covered today

| Class | What could go wrong | What the proxy does | Test |
| --- | --- | --- | --- |
| Lookup before authorization | Resolving a name before checking the rules turns every refused `CONNECT` into a DNS query the agent chose, a slow way out and a probe. | Rules are checked on the `CONNECT` target before any lookup; a name no rule allows is never resolved or dialled. Nothing is dialled until a request inside the tunnel is allowed. | `TestThreatNoLookupBeforeAuthorization` |
| Certificate before authorization | Minting a leaf certificate for any requested name costs work and confirms names. | A leaf is minted only for a host that passed the rules; the cache is bounded. | `TestThreatNoLookupBeforeAuthorization`, `TestCertificateCacheBounded` |
| Method and path override headers | Servers that obey `X-HTTP-Method-Override` or `X-Original-URL` run another method or path than the rule allowed. | A path rewrite header is refused; a method override passes only as one method the rules also allow on that path. HTTP/1.1, HTTP/2, plain `http://` and WebSocket handshakes alike. | `TestThreatOverrideHeaders`, `TestThreatOverrideHeadersPlainHTTP`, `TestThreatOverrideHeadersWebSocket` |
| Proxy and server read the path differently | The proxy matches a normalised path while the server decodes the raw one (`%2e%2e`, `..;`, `//`). | Percent-encoded paths, dot segments (also with `;` parameters), `//`, backslashes and NUL are refused; the forwarded path is the one the rules matched. | `TestConformanceRules`, `TestDotSegmentsWithParametersRefused`, `TestPathBoundaries` |
| Request smuggling | A second or disguised request rides inside the first and reaches the server unchecked. | One request per tunnel, parsed and written afresh upstream. | `TestConformanceSmuggling` |
| Protocol switch as a raw tunnel | An `Upgrade` (h2c, a custom token, WebSocket) turns an allowed endpoint into an uninspected byte stream. | Every `Upgrade` is refused except a WebSocket handshake a `WEBSOCKET` rule allows; HTTP/2 extended `CONNECT` is not offered. | `TestThreatUpgradeIsNotATunnel`, `TestConformanceNoHTTP2WebSockets`, `TestWebSocketRefused` |
| Streams that outlive a policy change | A WebSocket opened before a rule was removed keeps running. | WebSockets close after one hour, and every tunnel closes when the proxy's policy or certificate changes or its control channel fails. | `TestWebSocketLifetime`, `TestRuntimeHealthControlFailureClosesTunnelsAndDeniesRequests`, `TestRuntimeHealthPinnedInputsQuarantineUntilPodReplacement` |
| Special-use addresses | A public name that resolves to a private, reserved or translated address reaches the local network. | Only ordinary public unicast is dialled. Special-use ranges and IPv6 forms that carry an IPv4 address (6to4, Teredo, IPv4-compatible, local-use NAT64) are refused; the well-known NAT64 prefix is judged by its IPv4 address. | `TestThreatSpecialUseAddresses`, `TestDestinationSafety` |
| Credentials on the wrong path | A credential the proxy adds travels over plain HTTP, on a WebSocket, or to a stand-in token's wrong host. | Credentials are added only to inspected HTTPS requests; plain `http://` and WebSockets refuse credential hosts and stand-in tokens. | `TestPlainHTTPRules`, `TestWebSocketRefusedOnCredentialHosts`, `TestAPIProviderFailsClosed` |
| Provider hosts as a free pass | A model provider's host is exempt from method and path rules. | Provider hosts get only their provider's routes, with the cell's own stand-in token; anything else is refused. | `TestAPIProviderRefusals`, `TestBrokeredRouteNeedsOptInLiveGrantAndMatchingToken` |
| Refusals as a reflection channel | A refusal that echoes the request lets the agent bounce data off the proxy. | A refusal names a reason code and guidance only, never the request or the rules. | `TestThreatRefusalsDoNotReflect`, `TestRefusalsNameTheReason` |
| One client starving the rest | One busy client holds every slot. | The proxy runs per cell, so its limits (32 tunnels, 8 WebSockets) bound that cell alone. | `TestWebSocketLimit` |
| Refused-request records as a leak | Recording refused requests for approval stores what the agent sent, such as a token in a query or a body. | The proxy keeps only the method, host, path and SHA-256 digests; a refused `CONNECT` to an unknown host is recorded by name, before any certificate or lookup; nothing is recorded for protected hosts, IP addresses or other ports. | `TestRefusalsRecordWhatApprovalWouldAdmit`, `TestRefusalsOnlyWhereApprovalCouldAdmit` |
| Audit back-pressure | A flood of refused requests fills a shared queue and stops allowed traffic, or slips under the counters. | The refused list is per cell and holds at most 128 entries (the oldest go, repeats are counted), skipping paths over 2 KiB; at most 1024 pending requests per cell are filed, and notifications are rate limited per hour. Every refusal is still counted in the proxy's metrics. | `TestRefusalsBounded`, `TestRefusalsLargeBody`, `TestRefusalCollectorFilesRequests` |
| Approvals wider in the network than in the proxy | An approved name opens in the cell's network policy before the proxy checks it, or stays open after it is revoked. | The controller widens the network policy before it writes the approvals document and narrows it after, writes nothing while the network policy has drifted, and never lists a protected host. | `TestAskModeApprovalsReachProxyAndNetwork`, `TestApprovalNetworkHosts` |

## With the feature

| Class | Feature | Requirement before it is switched on |
| --- | --- | --- |
| Hidden or fronted names in pass-through | TLS pass-through | Refuse a ClientHello with Encrypted Client Hello or ESNI; bind the tunnel to the name's own addresses and refuse shared CDN address ranges; no `*.` pass-through under a shared-hosting suffix. |
| Unmetered pass-through | TLS pass-through, LAN and TCP grants | Byte counts, an idle and a lifetime limit, a per-cell cap, and an audit record with the name, the address and the bytes, labelled "not inspected". |
| Reusable approvals | Exact approvals | The approval covers everything that changes the request's meaning: method, path, the exact forwarded query and body, and any header outside a fixed allowed set. |
| Self-granted access | Learning windows | Learned access is limited to the window, reviewable, and expires unless a person keeps it; the agent cannot make it permanent. |
| WebSocket over HTTP/2 | Extended `CONNECT` | The same `WEBSOCKET` gate, limits and lifetime as HTTP/1.1, and frame counts and sizes in the audit. |

## Outside the proxy's view

Some limits are not the proxy's to close and are stated so no one relies on
it for them:

- A model provider allowed by a rule can fetch URLs or call tools server-side
  on the agent's behalf; the proxy sees only the request to the provider.
- Anything the cell can reach without the proxy (a Git host it may push to,
  a CI system that runs what it pushes) is a way out the proxy cannot see.
  Keep those paths as narrow as the rules.
- Request bodies are forwarded, not classified: an allowed write can carry
  source code or secrets.
- The inspection CA signs certificates for any host the rules allow, so it
  cannot carry name constraints. It is per project, its private key stays in
  the control ledger and the proxy, and a new generation replaces it
  ([security](security.md#https-enforcement)).
