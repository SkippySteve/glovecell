package network

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

// ClusterReadPolicyName is the one CiliumNetworkPolicy per project namespace
// that lets a cell's worker reach the Kubernetes API server (and, optionally,
// one read-only MCP service) for the opt-in cluster read feature
// (docs/cluster-read.md). The controller owns it.
const ClusterReadPolicyName = "cluster-read"

// ClusterReadPolicyLabel marks that policy for audits and admission.
const ClusterReadPolicyLabel = "projects.agentwork.dev/cluster-read"

// MCPTarget is one in-cluster read-only MCP service a cell may reach.
type MCPTarget struct {
	// URL is what the worker uses, for example
	// http://mcp-grafana.monitoring.svc.cluster.local:8000. The host must be a
	// full cluster DNS name.
	URL string `json:"url"`
	// Namespace and Selector name the MCP pods the policy allows.
	Namespace string            `json:"namespace"`
	Selector  map[string]string `json:"selector"`
	// Port is the pod port (after Service translation).
	Port int `json:"port"`
}

// Host returns the host name of URL.
func (m MCPTarget) Host() string {
	u, err := url.Parse(m.URL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// ClusterReadTarget is what a cluster-read cell may reach, and nothing else.
type ClusterReadTarget struct {
	// Server is the API server URL the worker's kubeconfig uses, for example
	// https://kubernetes.default.svc.cluster.local:443.
	Server string `json:"server"`
	// APIServerPort is the API server's own port (after Service translation),
	// usually 6443. Cilium evaluates policy after that translation.
	APIServerPort int `json:"apiServerPort"`
	// APIServerCIDRs are optional single control-plane addresses (/32) for
	// installations where the kube-apiserver entity does not match them.
	APIServerCIDRs []string `json:"apiServerCIDRs,omitempty"`
	// MCP is an optional read-only MCP service reached over the cluster network.
	MCP *MCPTarget `json:"mcp,omitempty"`
}

// ServerHost returns the host name of Server.
func (t ClusterReadTarget) ServerHost() string {
	u, err := url.Parse(t.Server)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func validPort(p int) bool { return p >= 1 && p <= 65535 }

// clusterName accepts a DNS name with at least one dot, so the worker's
// resolver (ndots 1) asks for it as written and the policy lists it exactly.
func clusterName(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}
	return strings.Contains(host, ".") && len(validation.IsDNS1123Subdomain(host)) == 0
}

// Validate refuses anything that is not a narrow, explicit target.
func (t ClusterReadTarget) Validate() error {
	u, err := url.Parse(t.Server)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || !clusterName(u.Hostname()) {
		return errors.New("cluster read server must be an https URL with a full cluster DNS name")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || !validPort(n) {
			return errors.New("cluster read server port is invalid")
		}
	}
	if !validPort(t.APIServerPort) {
		return errors.New("cluster read apiServerPort must be 1-65535")
	}
	for _, raw := range t.APIServerCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil || prefix.Bits() != prefix.Addr().BitLen() || !prefix.Addr().IsGlobalUnicast() {
			return fmt.Errorf("cluster read apiServerCIDRs entry %q must be one host address (/32)", raw)
		}
	}
	if t.MCP == nil {
		return nil
	}
	m := t.MCP
	mu, err := url.Parse(m.URL)
	if err != nil || (mu.Scheme != "http" && mu.Scheme != "https") || mu.User != nil || mu.RawQuery != "" || !clusterName(mu.Hostname()) {
		return errors.New("cluster read mcp url must be an http(s) URL with a full cluster DNS name")
	}
	if len(validation.IsDNS1123Label(m.Namespace)) != 0 || len(m.Selector) == 0 || !validPort(m.Port) {
		return errors.New("cluster read mcp requires an explicit namespace, pod selector and port")
	}
	for key, value := range m.Selector {
		if len(validation.IsQualifiedName(key)) != 0 || len(validation.IsValidLabelValue(value)) != 0 || value == "" || key == "io.kubernetes.pod.namespace" {
			return errors.New("invalid cluster read mcp pod selector")
		}
	}
	return nil
}

// ClusterReadPolicy is implemented by network providers that can open the API
// server (and one MCP service) to a cell's worker without widening anything
// else. The standard NetworkPolicy provider does not implement it: cluster
// read fails closed there.
type ClusterReadPolicy interface {
	ClusterReadObject(namespace, uid string, target ClusterReadTarget) *unstructured.Unstructured
}

// ClusterReadObject selects only the project's worker pod and allows: the API
// server on its port, the optional MCP pods on their port, and DNS for exactly
// those two names. The worker's other egress rules are unchanged (Cilium
// policy is additive), so everything else stays denied.
func (c Cilium) ClusterReadObject(ns, uid string, t ClusterReadTarget) *unstructured.Unstructured {
	c = c.defaults()
	tcp := func(p int) []any {
		return []any{map[string]any{"ports": []any{map[string]any{"port": strconv.Itoa(p), "protocol": "TCP"}}}}
	}
	names := []any{map[string]any{"matchName": t.ServerHost()}}
	egress := []any{
		map[string]any{"toEntities": []any{"kube-apiserver"}, "toPorts": tcp(t.APIServerPort)},
	}
	if len(t.APIServerCIDRs) > 0 {
		cidrs := make([]any, 0, len(t.APIServerCIDRs))
		for _, cidr := range t.APIServerCIDRs {
			cidrs = append(cidrs, cidr)
		}
		egress = append(egress, map[string]any{"toCIDR": cidrs, "toPorts": tcp(t.APIServerPort)})
	}
	if m := t.MCP; m != nil {
		labels := map[string]any{"k8s:io.kubernetes.pod.namespace": m.Namespace}
		for k, v := range m.Selector {
			labels["k8s:"+k] = v
		}
		egress = append(egress, map[string]any{"toEndpoints": []any{map[string]any{"matchLabels": labels}}, "toPorts": tcp(m.Port)})
		names = append(names, map[string]any{"matchName": m.Host()})
	}
	dns := map[string]any{
		"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{"k8s:io.kubernetes.pod.namespace": c.DNSNamespace, "k8s:k8s-app": "kube-dns"}}},
		"toPorts":     []any{map[string]any{"ports": []any{map[string]any{"port": "53", "protocol": "ANY"}}, "rules": map[string]any{"dns": names}}},
	}
	egress = append(egress, dns)
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy",
		"metadata": map[string]any{"name": ClusterReadPolicyName, "namespace": ns,
			"labels": map[string]any{api.OwnerLabel: uid, ClusterReadPolicyLabel: ClusterReadPolicyName}},
		"spec": map[string]any{
			"endpointSelector": map[string]any{"matchLabels": map[string]any{"projects.agentwork.dev/role": "worker", api.OwnerLabel: uid}},
			"egress":           egress,
		},
	}}
}
