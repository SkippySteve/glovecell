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

- Leave `apiKey` out to change the URL or models and keep the stored key.
  Send a new `apiKey` to rotate it; running projects pick it up without a
  restart.
- `GET /api/v1/api-providers` lists endpoints with `hasKey`, who changed
  them and when. It never returns a key.
- `DELETE /api/v1/api-providers/abliterated` removes the endpoint and its key.
  Projects that use it lose access at their next reconcile.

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

or `POST /api/v1/workspaces/<name>/providers` with `{"name": "api-abliterated"}`
from the console, which also works while the project runs. API providers do not
need the subscription lease broker (`PROVIDER_LEASES_SECRET`), and the chart's
admission policy accepts them when brokered providers are off. A project may use
up to 8 API providers next to its brokered ones. Removing the entry revokes
access.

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
  other path, method or token is refused. It rereads the documents on every
  request, so a revoked or rotated grant applies at once.
- **Fails closed.** An endpoint that is missing, has no key, uses a host that
  a fixed proxy rule or a brokered provider already owns, or shares its host
  with another endpoint is left out of the project with a warning in the
  controller log. Two endpoints on one host are both left out, because the
  proxy could not tell which key to send.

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
- A console page; until it lands, use the API above.
