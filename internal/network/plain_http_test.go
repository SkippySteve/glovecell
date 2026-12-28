package network

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ciliumPorts maps each proxy egress port to the FQDN entries it may reach.
func ciliumPorts(t *testing.T, obj *unstructured.Unstructured) map[string][]any {
	t.Helper()
	egress, _, _ := unstructured.NestedSlice(obj.Object, "spec", "egress")
	ports := map[string][]any{}
	for _, rule := range egress {
		r := rule.(map[string]any)
		fqdns, ok := r["toFQDNs"].([]any)
		if !ok {
			continue
		}
		for _, tp := range r["toPorts"].([]any) {
			for _, p := range tp.(map[string]any)["ports"].([]any) {
				port := p.(map[string]any)["port"].(string)
				ports[port] = append(ports[port], fqdns...)
			}
		}
	}
	return ports
}

func TestCiliumPlainHTTPOpensPort80ToPlainHostsOnly(t *testing.T) {
	hosts := []string{"git.example.com", "deb.example.org", "*.docs.example.org"}
	without := ciliumPorts(t, Cilium{}.Objects("project", "uid", hosts, nil)[1])
	if _, ok := without["80"]; ok {
		t.Fatalf("port 80 without a PlainHTTP rule: %v", without)
	}
	// A wildcard or a host the proxy does not reach over HTTPS never gets port 80.
	with := ciliumPorts(t, Cilium{}.Objects("project", "uid", hosts, []string{"deb.example.org", "*.docs.example.org", "other.example.net"})[1])
	if want := []any{map[string]any{"matchName": "deb.example.org"}}; !reflect.DeepEqual(with["80"], want) {
		t.Fatalf("port 80 reaches %v, want %v", with["80"], want)
	}
	if len(with["443"]) != 3 {
		t.Fatalf("port 443 changed: %v", with["443"])
	}
}

func TestNetworkPolicyPlainHTTPAddsPort80WithPlainRulesOnly(t *testing.T) {
	for _, plain := range [][]string{nil, {"deb.example.org"}} {
		proxy := asNetworkPolicy(t, nativePolicy().Objects("project-a", "uid-a", []string{"git.example.com", "deb.example.org"}, plain)[1])
		blocks := 0
		for _, rule := range proxy.Spec.Egress {
			if len(rule.To) != 1 || rule.To[0].IPBlock == nil {
				continue
			}
			blocks++
			keys := portKeys(t, rule.Ports)
			if !keys["443/TCP"] || keys["80/TCP"] != (plain != nil) || len(keys) != 1+len(plain) {
				t.Fatalf("plain %v: public egress ports %v", plain, keys)
			}
		}
		if blocks != 2 {
			t.Fatalf("plain %v: %d public egress rules", plain, blocks)
		}
	}
}
