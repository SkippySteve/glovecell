# Read-only cluster access for a cell (opt-in)

Off by default. When an installation turns it on for a named cell, an agent in
that cell can look at the cluster (`kubectl get`, `describe`, `top`, events,
pod status) and, optionally, query a read-only Grafana MCP service. It cannot
change anything, read Secrets, read pod logs or exec into a pod.

## What a listed cell gets

| Piece | What it is |
| --- | --- |
| ServiceAccount `cluster-read` | In the cell's namespace. The worker pod runs as it, with the usual one-hour projected token (never a long-lived one). |
| ClusterRole (chart) | `get`, `list`, `watch` on core objects (not Secrets), on every resource of the API groups in `clusterRead.apiGroups` / `extraApiGroups`, and `get` on `/version`, `/healthz`, `/livez`, `/readyz`. No `secrets`, no `pods/log`, no `pods/exec`, no `pods/attach`, no `pods/portforward`, no `serviceaccounts/token`, no write verb. |
| ClusterRoleBinding | One per listed cell, created by the controller, naming only that cell's `cluster-read` ServiceAccount. The chart itself never binds the role. |
| kubeconfig + `kubectl` | A ConfigMap `cluster-read` (server and CA, token read from the projected file), mounted at `/run/cluster-read`; `KUBECONFIG` points at it. `kubectl` is in the workspace image. |
| CiliumNetworkPolicy `cluster-read` | Worker pods of that cell only. Egress to the API server (entity `kube-apiserver` on the configured port, plus optional single `/32` control-plane addresses), optionally one MCP service (namespace, pod labels, port), and DNS for those two names only. Nothing else is opened. |
| MCP (optional) | `GLOVECELL_GRAFANA_MCP_URL` and, with `grafanaMCP.tokenSecret`, a copy of the bearer token mounted at `/run/cluster-read-mcp/token`. |

The worker's own `NO_PROXY` gains the two cluster names, so this traffic goes
straight to the API server and MCP service (and is allowed by the policy
above) instead of through the cell's egress proxy.

## Turning it on

```yaml
clusterRead:
  enabled: true
  cells: [control-namespace/work]   # <namespace>/<name>, at most 16
  target:
    apiServerPort: 6443
  grafanaMCP:              # optional
    url: http://mcp-grafana.monitoring.svc.cluster.local:8000
    namespace: monitoring
    podLabels: {app.kubernetes.io/name: mcp-grafana}
    port: 8000
    tokenSecret: mcp-grafana-token   # key "token", in the release namespace
```

Rules the chart and the controller enforce:

- It needs `NETWORK_PROVIDER=cilium` (the standard NetworkPolicy API cannot
  name the API server or scope one cell), and `admissionPolicies.enabled`. The
  chart refuses to render otherwise, and the controller refuses to start with
  cells listed and no Cilium provider.
- The list lives in the installation's values, never in the ProjectWorkspace,
  so nobody who can edit a cell can widen it. Each entry is
  `<namespace>/<name>`: names are only unique within a namespace, so a bare
  name is refused (by the chart and by the controller), and a same-named
  ProjectWorkspace in another namespace gets nothing. Creating a cell does not
  grant access either: only the installation's list does.
- The controller may bind only the read-only role, and only for the
  `cluster-read` ServiceAccount of one project namespace (`apc-` plus 32 hex
  digits). Kubernetes lets a principal that can create bindings bind any role
  whose permissions it already holds, so the `bind` rule alone does not stop
  the controller binding its own role. A ValidatingAdmissionPolicy
  (`...-cluster-read-binding`, `failurePolicy: Fail`) is what does: for the
  controller's user it allows only CREATE and DELETE of a binding that names
  exactly the pinned ClusterRole, exactly one `cluster-read` ServiceAccount in
  a namespace matching `^apc-[0-9a-f]{32}$`, and is itself named after that
  namespace. UPDATE is always refused. Other users are not matched. The test
  `TestClusterReadBindingPolicyOnAPIServer` evaluates this CEL on a local API
  server.
- **Fail closed.** Before it grants anything the controller checks that the
  policy and its binding (with action `Deny`) exist. If either is missing
  (install or upgrade ordering, a hand deletion) it grants nothing and says so.
- The chart refuses to render an `apiGroups` / `extraApiGroups` entry that is
  empty (the core group), a wildcard, or a group known to hold secret material
  (for example `external-secrets.io`, `cert-manager.io`, `bitnami.com`), and a
  list with `enabled: false`.
- **Fixed at creation.** The pod specification carries the feature (a different
  ServiceAccount, a volume), like the session hub. A cell listed after it was
  created gets nothing and the controller reports that it must be recreated.
  List the cell first, then create it.

## Turning it off, and revocation

Remove the cell from `clusterRead.cells` (or set `enabled: false` after
emptying the list). The controller deletes the ClusterRoleBinding first and
confirms it is gone, records `cluster-read-revoked` in the audit trail, then
removes the policy, the MCP token copy, the kubeconfig ConfigMap and the
ServiceAccount (so a token minted for it by hand dies and a pod that still
mounts it fails to restart). Deleting the cell revokes in the same order, and
the deletion does not finish until the binding is verified gone. Recreate the
cell so the pod drops the mount.

When the controller starts it also deletes every cluster read binding that
belongs to no listed, existing cell (a workspace removed while the controller
was down, a cell unlisted and then deleted).

The chart refuses to render with `enabled: false` while `cells` is still
listed: the controller can only revoke while the feature is on, so empty the
list, let it reconcile, then switch the feature off.

## What this does not do

It does not give the agent a way to read Secrets through the Kubernetes API,
read `pods/log`, change objects, exec into a pod, or reach any other address.

What a listed cell can still see, so the decision to list it is informed:

- Pod specifications in every namespace, including literal environment
  variable values, and ConfigMaps in every namespace. Some charts put
  credentials in ConfigMaps (monitoring or data source configuration) or in
  literal pod environment values; the role cannot tell them apart. Listing a
  cell discloses these to anyone who can steer its agent (prompt injection
  included).
- Other cells' ProjectWorkspaces and their grants (`projects.agentwork.dev`),
  and all RBAC objects (`rbac.authorization.k8s.io`): the map of who can do
  what.
- With an MCP token, whatever that one shared token allows. A Grafana MCP
  service with Loki or log datasources reaches pod logs through its own query
  tools, so "no pod logs" holds for the Kubernetes API only, not end to end.
  Use a Grafana service account limited to the datasources the cell needs, and
  one token per installation is copied to every listed cell.
- Custom resources in groups you add. Every resource of a listed group is
  readable, including resources of operators that mirror secret data (the chart
  refuses the well-known ones, not every possible one).

The API groups list is a reviewed default. Aggregated or custom resources that
hold sensitive data belong in no group listed here; check `extraApiGroups`
before adding one, because every resource in a listed group is readable.
