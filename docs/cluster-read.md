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
  cells: [work]            # ProjectWorkspace names, at most 16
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
  so nobody who can edit a cell can widen it.
- The controller may bind only the read-only role, and only for
  `cluster-read` ServiceAccounts in project namespaces. A ValidatingAdmissionPolicy
  (`...-cluster-read-binding`) repeats that for its ClusterRoleBinding writes.
- **Fixed at creation.** The pod specification carries the feature (a different
  ServiceAccount, a volume), like the session hub. A cell listed after it was
  created gets nothing and the controller reports that it must be recreated.
  List the cell first, then create it.

## Turning it off, and revocation

Remove the cell from `clusterRead.cells` (or set `enabled: false` after
emptying the list). The controller deletes the ClusterRoleBinding first and
confirms it is gone, records `cluster-read-revoked` in the audit trail, then
removes the policy and the MCP token copy. The ServiceAccount and ConfigMap stay
(they carry no permission). Deleting the cell revokes in the same order, and the
deletion does not finish until the binding is verified gone. Recreate the cell
so the pod drops the mount and the ServiceAccount.

If `enabled` is switched off while cells are still listed the chart stops
installing the role, but the controller no longer runs the revoke path, so empty
the list first and let it reconcile.

## What this does not do

It does not give the agent a way to read Secrets or logs, change objects,
reach other namespaces' private data through exec, or reach any other address.
An agent that needs pod logs uses the logging system (for example the MCP
service's log queries), whose own role decides what it may see.

The API groups list is a reviewed default. Aggregated or custom resources that
hold sensitive data belong in no group listed here; check `extraApiGroups`
before adding one, because every resource in a listed group is readable.
