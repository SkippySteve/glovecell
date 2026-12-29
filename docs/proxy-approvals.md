# Proxy approvals

A project's rules are written ahead of time. Approvals are what a person adds
afterwards: an agent hits a refusal, someone looks at it and allows it. The
cell proxy reads approvals from one document, separate from the project's
pinned policy, on every request, so an approval works on the agent's next
request and a removed one stops working on the next request after it.

Approvals are **off** unless the proxy's policy sets `approvals: true`; the
controller sets it only in Ask mode ([below](#in-a-project-cell)). Without
it the document is ignored even if it exists.

## Kinds

| Kind | Example | Covers |
| --- | --- | --- |
| Path rule | `docs.example.org`, `/api/*/reference`, `GET` | That path pattern on that host, with the listed methods (or any method). |
| Host rule | `docs.example.org`, `GET HEAD` | Every path on that host. |
| Wildcard rule | `*.cdn.example.com`, `GET` | Every subdomain at any depth; the base domain too only when `Apex` is set. |
| Exact approval | `POST hooks.example.net/v1/send?ref=main` with one body | That one request, byte for byte (below). |

Path patterns use `/`-separated segments. A segment is a literal, may contain
`*` (any characters inside that one segment), or is `**` (any number of whole
segments). A pattern whose last segment has a `*` also covers everything below
it: `/pub/*` matches `/pub/a` and `/pub/a/b/c` but not `/pub`. A pattern with
no `*` matches exactly that path, ignoring a trailing slash (`/v1/send`
also matches `/v1/send/`). Wildcards over a public suffix (`*.co.uk`) or
a shared hosting platform (`*.github.io`, `*.amazonaws.com`, tunnel and
wildcard-DNS services) are refused, because anyone can create a site there.
The rules come from `internal/egressrules`, which has no dependency on the
proxy, so other egress proxies can use the same matching.

## Exact approvals

An exact approval admits one request: the same method, host and path, and
the same raw query, body and forwarded headers, compared by SHA-256:

- the query is hashed as sent, `?` included, so `?a=1&b=2`, `?b=2&a=1`,
  `?a=%31` and a bare `?` are four different requests;
- the body is hashed in full; a body over 1 MiB never matches;
- only these headers are forwarded, and their names and values are hashed:
  `Accept`, `Accept-Encoding`, `Accept-Language`, `Cache-Control`,
  `Content-Type`, `If-Modified-Since`, `If-None-Match`, `Range`,
  `User-Agent`. Every other header (`Authorization`, `Cookie`, custom
  headers, method-override headers) and all trailers are dropped.

So the same request can be sent again, but nothing new can ride along with
it. An exact approval is for an anonymous request, such as a download or a
webhook; an API that needs a sign-in gets a rule.

## What approvals never do

- Reach a host where the proxy adds credentials (the Git host, GitHub, model
  providers, API-key providers, the reader), a vendor telemetry host, a host
  on the private-host list, or a host the platform floor denies. A wildcard
  that covers such a host still skips it. A denied `*.domain` counts as
  covering every depth below it (`a.b.domain` too), and only a host name in
  canonical form (lower case, no trailing dot) can be approved at all, so
  `api.example.com.` is not a way around these checks.
- Allow plain `http://`, a WebSocket, a GitHub repository rule or a
  connection without inspection. Those keep their own rules.
- Cause a DNS lookup or a certificate for a name they do not cover. The
  `CONNECT` check compares names only, before any lookup.

## The document

The proxy reads the document through `Server.Approvals`, a function that
returns its bytes, so the store behind it can be anything: in a cluster cell,
the controller writes it to the gateway file `egress-approvals`; on a single
machine, a local database can serve it.

```json
{
  "revision": 7,
  "rules": [
    {"ID": "…", "Kind": "path", "Host": "docs.example.org", "Path": "/api/*/reference", "Methods": ["GET"], "Actor": "ana", "Created": 1798000000, "Expires": 1798086400}
  ],
  "requests": [
    {"id": "…", "host": "hooks.example.net", "method": "POST", "path": "/v1/send", "query": "<sha256>", "body": "<sha256>", "headers": "<sha256>", "actor": "ana", "created": 1798000000}
  ]
}
```

Each entry's ID is derived from its scope, and the proxy checks it, so an
entry cannot claim one scope and hold another. The proxy rejects the whole
document if any entry is invalid: an unknown field, a rule kind other than
path, host or wildcard, pass-through, more than 128 rules or 128 exact
approvals, or a document over 128 KiB. A rejected or unreadable document
admits nothing. With the runtime guard on
([proxy runtime health](proxy-runtime-health.md)), approvals turned on in the
policy require the document from the start, and a document that later
disappears or turns invalid quarantines the proxy.

`ExactRequest` computes an exact approval from a request, so a store that
records a refused request can offer approving exactly that request.

## Refused requests

With approvals on, the proxy keeps a short list of the requests it refused
that an approval could admit, so a person has something to approve from:

- a request to an inspected host: method, host, path and the three digests
  of its exact approval (never the query, body or header values);
- a `CONNECT` to a host no rule covers: the host name only, refused before
  any certificate or DNS lookup.

Nothing is recorded for hosts no approval may reach (above), ports other
than 443, IP addresses, or paths over 2 KiB. Repeats of the same request add
to its count. The list holds at most 128 entries, the oldest going first,
and is emptied when it is read (the `refusals` op of
`agent-project-controller download-grant`, run in the proxy container).

## In a project cell

Ask mode is off unless the deployment sets `EGRESS_APPROVALS_ENABLED=true`
(chart `config.EGRESS_APPROVALS_ENABLED`). It needs the database and the
worker exec role; the controller refuses to start otherwise. With it on,
every project whose access profile sets `approveRequests` is in Ask mode,
and the console offers the Ask level for projects
([access levels](access-levels.md#ask-mode-for-project-sandboxes)).

1. **Refusals become requests.** About every 30 seconds the controller reads
   each running Ask-mode proxy's refused list over the exec channel it
   already uses for downloads, and files every entry as a pending access
   request (`requestedBy: proxy`). The phone notification, when configured,
   says a request is waiting; it is rate limited per hour.
2. **A person decides.** An approver approves or denies the request in the
   console, or adds a broad web rule (a path pattern on one host, a whole host
   or a `*.domain`) for a day, a week, a month or until removed. Everything is
   recorded with the approver and reason ([database](database.md)).
3. **The proxy and network follow.** The controller writes the active
   approvals and rules into the proxy's `egress-approvals` gateway file and
   lists the approved names in the proxy's network policy, so DNS and port
   443 open for exactly those names. The network widens before the document
   is written and narrows after it changes, so neither layer admits more than
   the other. An approval takes effect within seconds and without a restart;
   switching Ask mode on or off restarts the proxy once.

What an approval admits in a project cell:

| Approved | Admits |
| --- | --- |
| An exact refused request | That one request again, byte for byte (the newest 128 such approvals). |
| A refused `CONNECT` to a host | `GET` and `HEAD` on every path of that host. Anything else to it is refused and filed again as an exact request. |
| A `GET` or `HEAD` filed through the API without digests | `GET` and `HEAD` on exactly that path; never a pattern. Other methods without digests admit nothing. |
| A broad web rule | What the rule says, until it expires or is removed. |

Limits:

- A `*.domain` rule covers every depth in the proxy, but the cluster's
  admission policy lets a network policy name only one level of wildcard
  (`*.cdn.example.com` matches `a.cdn.example.com`, not
  `a.b.cdn.example.com`). Deeper names stay blocked at the network layer;
  add a rule for the deeper domain.
- A request with a body over 1 MiB has no exact approval; it is not filed,
  and only a broad rule admits it.
- When Ask mode is switched off, the document is emptied (not removed, which
  the runtime guard would treat as tampering) and the approved names leave
  the network policy.
- While the database is down, the proxy keeps the document it has and
  refusals stay in its list until the next read.
