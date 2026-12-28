package network

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var collector = &Scraper{Namespace: "openobserve-collector", Selector: map[string]string{"app.kubernetes.io/instance": "openobserve-collector.o2c-openobserve-collector-gateway"}}

func specs(objects []*unstructured.Unstructured) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, o := range objects {
		spec, _, _ := unstructured.NestedMap(o.Object, "spec")
		out[o.GetName()] = spec
	}
	return out
}

func encoded(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestCellTelemetryRulesOnlyWhenSwitchedOn(t *testing.T) {
	off := specs(Cilium{}.Objects("apc-x", "uid", []string{"git.example.com"}, nil))
	on := specs(Cilium{Telemetry: collector}.Objects("apc-x", "uid", []string{"git.example.com"}, nil))
	for _, name := range []string{"worker", "proxy"} {
		if strings.Contains(encoded(off[name]), "4318") || strings.Contains(encoded(off[name]), "9464") {
			t.Fatalf("%s policy opens telemetry ports while switched off", name)
		}
		if encoded(StripTelemetry(on[name])) != encoded(StripTelemetry(off[name])) {
			t.Fatalf("%s: switching telemetry on changes more than telemetry rules", name)
		}
	}
	// Worker: one new egress, to its own proxy pod on 4318 only. Never 9464.
	wEgress := on["worker"]["egress"].([]any)
	last := encoded(wEgress[len(wEgress)-1])
	if !strings.Contains(last, `"port":"4318"`) || !strings.Contains(last, `"projects.agentwork.dev/role":"proxy"`) || strings.Contains(encoded(on["worker"]), "9464") {
		t.Fatalf("worker telemetry egress wrong: %s", last)
	}
	// Proxy: no new egress at all.
	if encoded(on["proxy"]["egress"]) != encoded(off["proxy"]["egress"]) {
		t.Fatal("cell telemetry gave the proxy pod new egress")
	}
	// Proxy ingress: worker on 4318; only the collector on 9464, at L4 with no
	// L7 rule (an L7 rule routes scrapes through the node's Envoy proxy).
	var intake, scrape string
	for _, rule := range on["proxy"]["ingress"].([]any) {
		e := encoded(rule)
		switch {
		case strings.Contains(e, `"port":"4318"`):
			intake = e
		case strings.Contains(e, `"port":"9464"`):
			scrape = e
		}
	}
	if !strings.Contains(intake, `"projects.agentwork.dev/role":"worker"`) || strings.Contains(intake, "openobserve") {
		t.Fatalf("intake rule wrong: %s", intake)
	}
	if !strings.Contains(scrape, `"k8s:io.kubernetes.pod.namespace":"openobserve-collector"`) || strings.Contains(scrape, `"role":"worker"`) ||
		strings.Contains(scrape, `"rules"`) || strings.Contains(intake, `"rules"`) {
		t.Fatalf("scrape rule wrong: %s", scrape)
	}
}

func TestStripTelemetryKeepsMixedRules(t *testing.T) {
	spec := map[string]any{"ingress": []any{
		map[string]any{"toPorts": []any{map[string]any{"ports": []any{map[string]any{"port": "3128"}, map[string]any{"port": "9464"}}}}},
		map[string]any{"ports": []any{map[string]any{"port": float64(4318)}}},
		map[string]any{"fromEntities": []any{"all"}},
	}}
	got := StripTelemetry(spec)["ingress"].([]any)
	if len(got) != 2 {
		t.Fatalf("a rule that also opens a non-telemetry port, or has no ports, must stay: %v", got)
	}
}

func TestCellTelemetryConfiguration(t *testing.T) {
	t.Setenv("NETWORK_PROVIDER", "cilium")
	t.Setenv("CELL_TELEMETRY_SCRAPER_JSON", `{"namespace":"openobserve-collector","selector":{"app.kubernetes.io/instance":"gw"}}`)
	p, err := FromEnvironment()
	if err != nil || CellTelemetry(p) == nil || CellTelemetry(p).Namespace != "openobserve-collector" {
		t.Fatalf("scraper not configured: %v %v", p, err)
	}
	for _, bad := range []string{`{"namespace":"","selector":{"a":"b"}}`, `{"namespace":"x","selector":{}}`, `{"namespace":"x","selector":{"io.kubernetes.pod.namespace":"y"}}`, `{"namespace":"x","selector":{"a":"b"},"port":1}`, `not json`} {
		t.Setenv("CELL_TELEMETRY_SCRAPER_JSON", bad)
		if _, err := FromEnvironment(); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	t.Setenv("CELL_TELEMETRY_SCRAPER_JSON", "")
	p, err = FromEnvironment()
	if err != nil || CellTelemetry(p) != nil {
		t.Fatal("cell telemetry must be off by default")
	}
	if err := (NetworkPolicy{Telemetry: collector, EnforcementAcknowledged: true, ClusterCIDRs: []string{"10.0.0.0/8"}}).Validate(); err == nil {
		t.Fatal("NetworkPolicy provider accepted cell telemetry")
	}
}

func TestToolHistoryRuleOnlyForThePuller(t *testing.T) {
	puller := &Scraper{Namespace: "glovecell-system", Selector: map[string]string{"app.kubernetes.io/component": "tool-history-puller"}}
	counters := specs(Cilium{Telemetry: collector}.Objects("apc-x", "uid", []string{"git.example.com"}, nil))
	if strings.Contains(encoded(counters["proxy"]), "9466") {
		t.Fatal("history port open without a puller")
	}
	on := specs(Cilium{Telemetry: collector, History: puller}.Objects("apc-x", "uid", []string{"git.example.com"}, nil))
	for _, name := range []string{"worker", "proxy"} {
		if encoded(StripTelemetry(on[name])) != encoded(StripTelemetry(counters[name])) {
			t.Fatalf("%s: switching history on changes more than telemetry rules", name)
		}
	}
	if strings.Contains(encoded(on["worker"]), "9466") || encoded(on["proxy"]["egress"]) != encoded(counters["proxy"]["egress"]) {
		t.Fatal("history opened worker or proxy egress")
	}
	var history []string
	for _, rule := range on["proxy"]["ingress"].([]any) {
		if e := encoded(rule); strings.Contains(e, `"port":"9466"`) {
			history = append(history, e)
			if strings.Contains(e, "9464") || strings.Contains(e, "4318") {
				t.Errorf("history rule shares ports: %s", e)
			}
		} else if strings.Contains(e, "glovecell-system") {
			t.Errorf("puller reaches another port: %s", e)
		}
	}
	if len(history) != 1 || !strings.Contains(history[0], `"k8s:io.kubernetes.pod.namespace":"glovecell-system"`) ||
		!strings.Contains(history[0], `"k8s:app.kubernetes.io/component":"tool-history-puller"`) || strings.Contains(history[0], `"rules"`) {
		t.Fatalf("history rule wrong: %v", history)
	}
	if (Cilium{History: puller}).Validate() == nil {
		t.Fatal("history accepted without cell telemetry")
	}
}

func TestToolHistoryConfiguration(t *testing.T) {
	t.Setenv("NETWORK_PROVIDER", "cilium")
	t.Setenv("CELL_TELEMETRY_SCRAPER_JSON", `{"namespace":"monitoring","selector":{"app":"collector"}}`)
	if p, err := FromEnvironment(); err != nil || ToolHistory(p) != nil {
		t.Fatal("tool history must be off by default")
	}
	t.Setenv("CELL_TOOL_HISTORY_PULLER_JSON", `{"namespace":"glovecell-system","selector":{"app.kubernetes.io/component":"tool-history-puller"}}`)
	p, err := FromEnvironment()
	if err != nil || ToolHistory(p) == nil || ToolHistory(p).Namespace != "glovecell-system" {
		t.Fatalf("puller not configured: %v", err)
	}
	t.Setenv("CELL_TOOL_HISTORY_PULLER_JSON", `{"namespace":"x","selector":{}}`)
	if _, err := FromEnvironment(); err == nil {
		t.Error("accepted a puller without a selector")
	}
	t.Setenv("CELL_TOOL_HISTORY_PULLER_JSON", `{"namespace":"glovecell-system","selector":{"a":"b"}}`)
	t.Setenv("CELL_TELEMETRY_SCRAPER_JSON", "")
	if _, err := FromEnvironment(); err == nil {
		t.Error("accepted tool history without cell telemetry")
	}
	t.Setenv("NETWORK_PROVIDER", "network-policy")
	if _, err := FromEnvironment(); err == nil {
		t.Error("NetworkPolicy provider accepted tool history")
	}
}
