# API-key providers

An operator can add any number of OpenAI-compatible model endpoints, each with
its own API key, and grant them to projects one by one. A project's agent then
uses them through OpenCode, which the workspace image includes. The API key
never enters the sandbox: the cell gets a stand-in token, and the project proxy
swaps it for the real key on the way out.

Use this for hosted models that have no subscription client of their own, for
example a provider that serves open-weight or fine-tuned models behind an
`/v1/chat/completions` API. Subscription clients (Grok, Cursor, Codex, Claude
Code) keep using [brokered providers](brokered-providers.md).

## Adding an endpoint

In the console, open **Providers**, then **Add endpoint**
([console](console.md#providers)). The API below does the same.

An endpoint has an id (a DNS label of at most 30 characters, such as
`abliterated`), an HTTPS base URL, the model names to offer, an optional
display name, and the API key. Add or change one with a signed-in OIDC
operator session (automation and static console credentials are refused):

```
PUT /api/v1/api-providers/abliterated
{"baseURL": "https://llm.example.com/v1",
 "models": ["big-model-70b"],
 "displayName": "Abliterated",
 "apiKey": "<the key>"}
```

- Leave `apiKey` out to change the models or display name and keep the
  stored key. Moving the base URL to another host or path needs the key again
  (`apiKey`), so a key is never sent to a place it was not entered for.
- Send a new `apiKey` to rotate it. Running projects pick it up without a
  restart once the controller has reconciled them and the kubelet has
  refreshed the proxy's Secret volume, usually within a minute or two.
- `GET /api/v1/api-providers` lists endpoints with `hasKey`, who changed
  them and when. It never returns a key.
- `DELETE /api/v1/api-providers/abliterated` first revokes `api-abliterated`
  from every project that has it (with the usual audit record), then removes
  the endpoint and its key. The answer lists the projects in `revokedFrom`. An
  endpoint added again under the same id starts with no projects.

The base URL must be `https://` on port 443 with a public host name: no IP
address, no user name, query or fragment, and no cluster or LAN names
(`.local`, `.internal`, `.lan`, `.home`, `.svc`, `.cluster.local` and similar).
Models are model ids as the endpoint expects them (at most 32).

Each endpoint is a Secret named `api-provider-<id>` in the controller's
namespace, labelled `projects.agentwork.dev/api-provider=<id>`, with
`endpoint.json` (URL, models, name, who changed it) and `api-key`. The
controller ignores Secrets without that label and never overwrites one.

## Granting it to a project

A project opts in with the provider name `api-<id>`:

```yaml
spec:
  providers:
  - name: api-abliterated
```

or `POST /api/v1/workspaces/<name>/providers` with
`{"name": "api-abliterated", "resourceVersion": "<the project's current
resourceVersion>"}` from the console, which also works while the project runs. API providers do not
need the subscription lease broker (`PROVIDER_LEASES_SECRET`), and the chart's
admission policy accepts them when brokered providers are off. A project may use
up to 8 API providers next to its brokered ones; the CRD refuses a ninth and a
`providerClassName` on an `api-` entry. Removing the entry revokes access.

## What runs where

```
operator --PUT--> controller namespace: Secret api-provider-<id> (URL, models, key)
                     | read on every reconcile
controller ---> per project that lists api-<id>:
                  model-access/api-providers   -> worker /run/model: URL, models, stand-in
                  proxy-ca/api-providers       -> proxy: host, path prefix, stand-in
                  proxy-ca/api-key-<id>        -> proxy: the real key
                  CiliumNetworkPolicy providers -> only the proxy may reach the host
```

- **Stand-in token.** Each cell gets `apc-api-…`, derived from the cell's own
  key and the endpoint id. It is not derived from the API key, does not change
  when the key rotates, and is useless outside that cell's proxy.
- **Proxy.** For an endpoint's host the proxy admits only `GET` and `POST`
  under the base URL's path (no encoded or dot segments, no query string on a
  `POST`). It checks the stand-in in constant time, removes `Cookie`,
  `X-Api-Key` and `Api-Key`, and sends `Authorization: Bearer <real key>`. Any
  other path, method or token is refused, and so is a stand-in sent to a host
  that has no endpoint. It rereads the documents on every request, so a change
  applies to the next request once the proxy's Secret volume has it.
- **Key bound to its route.** Each `api-key-<id>` file holds the key together
  with the host and path it belongs to. The proxy sends the key only when that
  matches the route it just read, so a Secret update between the two reads
  cannot pair one host's request with another host's key.
- **Echoes are scrubbed.** The proxy asks the endpoint for an uncompressed (or
  transport-gzip) answer and replaces the real key with a marker wherever it
  appears in response headers, trailers or the body, so an endpoint that
  echoes request headers cannot hand the key to the cell. A response it cannot
  read is refused.
- **Fails closed.** An endpoint that is missing, has no key, uses a host that
  a fixed proxy rule or a brokered provider already owns, or shares its host
  with another endpoint is left out of the project with a warning in the
  controller log. Two endpoints on one host are both left out, because the
  proxy could not tell which key to send.

## Trust boundary

Adding an endpoint trusts its operator with the key and with everything the
project's agent sends it: prompts, code and tool output. The proxy keeps the key
out of the cell and limits the cell to that host and path; it does not limit
what the endpoint does with the requests. Add only endpoints you would hand the
project's code to.

## OpenCode in the cell

The workspace image includes OpenCode 2.4.5 (MIT) at `/opt/opencode`, with
`opencode` on the path as a small launcher (`scripts/apc-opencode.py`). It reads
`/run/model/api-providers`, writes `/workspace/.apc/opencode/opencode.json`
(mode 0600) with one `@opencode/ai/providers/openai-compatible` provider per
endpoint, and starts OpenCode with that config and with its updater, model
catalog download and free models turned off. The first endpoint's first model
is the default; pick another with `/models` or `--model <id>/<model>`.

```
opencode                       # interactive
opencode run "Fix the failing test"
```

OpenCode reaches the endpoint through the project proxy (`HTTPS_PROXY`) and
trusts the proxy's certificate through `NODE_EXTRA_CA_CERTS`, both already set
in the worker. The launcher refuses a document that holds anything but stand-in
tokens and drops variables that would load another config or send requests
around the proxy. After a grant changes, restart OpenCode (`opencode service
restart` if the background service is running) so it reads the new list.

## Not covered

- Endpoints that need another auth header than `Authorization: Bearer`, or a
  host shared with another endpoint.
- Providers that are not OpenAI-compatible. OpenCode's other provider packages
  could be added later, with their own proxy rules.
