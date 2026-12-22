package installation

import (
	"encoding/json"
	"strings"
	"testing"
)

// Cluster read is off by default. On, the chart installs one read-only
// ClusterRole (get, list, watch; no Secrets, pods/log or exec), lets the
// controller bind only that role, never binds it cluster-wide itself, and adds
// the policy that confines the controller's ClusterRoleBinding writes.
func TestChartClusterRead(t *testing.T) {
	requireHelm(t)
	const role = "test-control-qualification-cluster-read"
	_, off, err := renderChart(t, databaseValues())
	if err != nil {
		t.Fatal(err)
	}
	if find(off, "ClusterRole", role) != nil || find(off, "ValidatingAdmissionPolicy", "test-control-qualification-cluster-read-binding") != nil {
		t.Fatal("cluster read objects rendered while off")
	}
	if dig(controllerConfig(t, off), "data", "CLUSTER_READ_JSON") != nil {
		t.Fatal("cluster read configured while off")
	}
	for _, o := range off {
		if o["kind"] != "ClusterRole" {
			continue
		}
		for _, r := range dig(o, "rules").([]any) {
			if res, _ := dig(r, "resources").([]any); contains(res, "clusterrolebindings") {
				t.Fatalf("controller may write ClusterRoleBindings while cluster read is off: %v", r)
			}
		}
	}

	values := databaseValues()
	values["clusterRead"] = map[string]any{
		"enabled": true,
		"cells":   []any{"work"},
		"grafanaMCP": map[string]any{
			"url": "http://mcp.monitoring.svc.cluster.local:8000", "namespace": "monitoring",
			"podLabels": map[string]any{"app": "mcp"}, "port": 8000, "tokenSecret": "mcp-token",
		},
	}
	_, on, err := renderChart(t, values)
	if err != nil {
		t.Fatal(err)
	}
	cr := find(on, "ClusterRole", role)
	if cr == nil {
		t.Fatal("cluster read ClusterRole missing")
	}
	for _, r := range dig(cr, "rules").([]any) {
		for _, v := range dig(r, "verbs").([]any) {
			if v != "get" && v != "list" && v != "watch" {
				t.Fatalf("write verb in the read role: %v", r)
			}
		}
		if res, _ := dig(r, "resources").([]any); len(res) > 0 {
			for _, bad := range []string{"secrets", "pods/log", "pods/exec", "pods/attach", "pods/portforward", "serviceaccounts/token"} {
				if contains(res, bad) {
					t.Fatalf("read role grants %s: %v", bad, r)
				}
			}
			// A wildcard resource list would cover Secrets, so it must stay out
			// of the core group.
			if contains(res, "*") {
				for _, g := range dig(r, "apiGroups").([]any) {
					if g == "" || g == "*" {
						t.Fatalf("wildcard resources in group %q", g)
					}
				}
			}
		}
	}
	for _, o := range on {
		if o["kind"] == "ClusterRoleBinding" && dig(o, "roleRef", "name") == role {
			t.Fatal("cluster read ClusterRole bound by the chart")
		}
	}
	bind, write := false, false
	for _, o := range on {
		if o["kind"] != "ClusterRole" {
			continue
		}
		for _, r := range dig(o, "rules").([]any) {
			names, _ := dig(r, "resourceNames").([]any)
			res, _ := dig(r, "resources").([]any)
			verbs, _ := dig(r, "verbs").([]any)
			if len(names) == 1 && names[0] == role && contains(verbs, "bind") {
				bind = true
			}
			if contains(res, "clusterrolebindings") && contains(verbs, "create") && !contains(verbs, "update") && !contains(verbs, "patch") {
				write = true
			}
		}
	}
	if !bind || !write {
		t.Fatalf("controller rules: bind=%v write=%v", bind, write)
	}
	pol := find(on, "ValidatingAdmissionPolicy", "test-control-qualification-cluster-read-binding")
	if pol == nil || find(on, "ValidatingAdmissionPolicyBinding", "test-control-qualification-cluster-read-binding") == nil {
		t.Fatal("cluster read binding policy missing")
	}
	if !strings.Contains(toJSON(pol), role) {
		t.Fatal("policy does not pin the read role")
	}
	cfgText, _ := dig(controllerConfig(t, on), "data", "CLUSTER_READ_JSON").(string)
	var cfg struct {
		Cells          []string
		ClusterRole    string
		MCPTokenSecret string
		Target         struct {
			Server string
			MCP    struct{ URL, Namespace string }
		}
	}
	if err := json.Unmarshal([]byte(cfgText), &cfg); err != nil {
		t.Fatalf("CLUSTER_READ_JSON %q: %v", cfgText, err)
	}
	if len(cfg.Cells) != 1 || cfg.Cells[0] != "work" || cfg.ClusterRole != role || cfg.MCPTokenSecret != "mcp-token" || cfg.Target.MCP.Namespace != "monitoring" {
		t.Fatalf("CLUSTER_READ_JSON %s", cfgText)
	}
}

// Cluster read refuses to render without its guards.
func TestChartClusterReadNeedsGuards(t *testing.T) {
	requireHelm(t)
	values := databaseValues()
	values["clusterRead"] = map[string]any{"enabled": true}
	values["admissionPolicies"] = map[string]any{"enabled": false}
	if _, _, err := renderChart(t, values); err == nil || !strings.Contains(err.Error(), "admissionPolicies") {
		t.Fatalf("rendered without admission policies: %v", err)
	}
	values = databaseValues()
	values["clusterRead"] = map[string]any{"enabled": true}
	cfg := values["config"].(map[string]any)
	cfg["NETWORK_PROVIDER"] = "network-policy"
	cfg["NETWORK_POLICY_ENFORCEMENT_ACKNOWLEDGED"] = "true"
	cfg["NETWORK_POLICY_CLUSTER_CIDRS_JSON"] = `["10.0.0.0/8"]`
	if _, _, err := renderChart(t, values); err == nil || !strings.Contains(err.Error(), "NETWORK_PROVIDER=cilium") {
		t.Fatalf("rendered without Cilium: %v", err)
	}
}

func contains(list []any, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
