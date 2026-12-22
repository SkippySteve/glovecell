package network

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func clusterReadTarget() ClusterReadTarget {
	return ClusterReadTarget{
		Server:        "https://kubernetes.default.svc.cluster.local:443",
		APIServerPort: 6443,
		MCP:           &MCPTarget{URL: "http://mcp.monitoring.svc.cluster.local:8000", Namespace: "monitoring", Selector: map[string]string{"app": "mcp"}, Port: 8000},
	}
}

func TestClusterReadObjectSelectsOnlyTheWorkerAndOpensOnlyTheTargets(t *testing.T) {
	target := clusterReadTarget()
	target.APIServerCIDRs = []string{"192.0.2.10/32"}
	obj := Cilium{}.ClusterReadObject("apc-x", "uid-1", target)
	if obj.GetName() != ClusterReadPolicyName || obj.GetNamespace() != "apc-x" || obj.GetLabels()[ClusterReadPolicyLabel] != ClusterReadPolicyName {
		t.Fatalf("metadata %v", obj.Object["metadata"])
	}
	sel, _, _ := unstructured.NestedMap(obj.Object, "spec", "endpointSelector", "matchLabels")
	if sel["projects.agentwork.dev/role"] != "worker" || sel["projects.agentwork.dev/workspace-uid"] != "uid-1" || len(sel) != 2 {
		t.Fatalf("selector %v", sel)
	}
	if _, found, _ := unstructured.NestedSlice(obj.Object, "spec", "ingress"); found {
		t.Fatal("policy touches ingress")
	}
	egress, _, _ := unstructured.NestedSlice(obj.Object, "spec", "egress")
	// API server entity, control-plane address, MCP pods, DNS.
	if len(egress) != 4 {
		t.Fatalf("%d egress rules: %v", len(egress), egress)
	}
	text := strings.ReplaceAll(strings.ReplaceAll(toString(egress), " ", ""), "\n", "")
	for _, want := range []string{"kube-apiserver", "6443", "192.0.2.10/32", "k8s:app:mcp", "8000", "kubernetes.default.svc.cluster.local", "mcp.monitoring.svc.cluster.local", "k8s:io.kubernetes.pod.namespace:monitoring"} {
		if !strings.Contains(text, want) {
			t.Errorf("egress lacks %s: %s", want, text)
		}
	}
	for _, bad := range []string{"0.0.0.0", "toFQDNs", "toEntities:[world", "world", "cluster\""} {
		if strings.Contains(text, bad) {
			t.Errorf("egress contains %s: %s", bad, text)
		}
	}
}

func TestClusterReadObjectWithoutMCP(t *testing.T) {
	target := clusterReadTarget()
	target.MCP = nil
	egress, _, _ := unstructured.NestedSlice(Cilium{}.ClusterReadObject("apc-x", "uid-1", target).Object, "spec", "egress")
	if len(egress) != 2 {
		t.Fatalf("%d egress rules: %v", len(egress), egress)
	}
}

func TestStandardNetworkPolicyCannotScopeClusterRead(t *testing.T) {
	var provider Provider = NetworkPolicy{}
	if _, ok := provider.(ClusterReadPolicy); ok {
		t.Fatal("the standard NetworkPolicy provider must fail closed for cluster read")
	}
}

func TestClusterReadTargetValidate(t *testing.T) {
	if err := clusterReadTarget().Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*ClusterReadTarget){
		"plain http":    func(t *ClusterReadTarget) { t.Server = "http://kubernetes.default.svc.cluster.local" },
		"credentials":   func(t *ClusterReadTarget) { t.Server = "https://u:p@kubernetes.default.svc.cluster.local" },
		"bare host":     func(t *ClusterReadTarget) { t.Server = "https://kubernetes" },
		"an IP literal": func(t *ClusterReadTarget) { t.Server = "https://10.0.0.1:6443" },
		"path":          func(t *ClusterReadTarget) { t.Server = "https://kubernetes.default.svc.cluster.local/x" },
		"port 0":        func(t *ClusterReadTarget) { t.APIServerPort = 0 },
		"cidr range":    func(t *ClusterReadTarget) { t.APIServerCIDRs = []string{"10.0.0.0/24"} },
		"loopback":      func(t *ClusterReadTarget) { t.APIServerCIDRs = []string{"127.0.0.1/32"} },
		"mcp port":      func(t *ClusterReadTarget) { t.MCP.Port = 70000 },
		"mcp namespace": func(t *ClusterReadTarget) { t.MCP.Namespace = "Bad_NS" },
	} {
		target := clusterReadTarget()
		mutate(&target)
		if target.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func toString(v any) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(fmt.Sprint(v), "map[", "{"), "]", "}"), "[", "{")
}
