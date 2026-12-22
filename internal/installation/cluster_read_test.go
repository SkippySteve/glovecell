package installation

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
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
		"cells":   []any{"test-control/work"},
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
	if !strings.Contains(toJSON(pol), `^apc-[0-9a-f]{32}$`) {
		t.Fatal("policy does not pin the project namespace shape")
	}
	guardRead := false
	for _, o := range on {
		if o["kind"] != "ClusterRole" {
			continue
		}
		for _, r := range dig(o, "rules").([]any) {
			res, _ := dig(r, "resources").([]any)
			names, _ := dig(r, "resourceNames").([]any)
			verbs, _ := dig(r, "verbs").([]any)
			if contains(res, "validatingadmissionpolicybindings") && len(names) == 1 && names[0] == "test-control-qualification-cluster-read-binding" && len(verbs) == 1 && verbs[0] == "get" {
				guardRead = true
			}
		}
	}
	if !guardRead {
		t.Fatal("controller cannot read its admission guard, so it would fail closed forever")
	}
	cfgText, _ := dig(controllerConfig(t, on), "data", "CLUSTER_READ_JSON").(string)
	var cfg struct {
		Cells           []string
		AdmissionPolicy string
		ClusterRole     string
		MCPTokenSecret  string
		Target          struct {
			Server string
			MCP    struct{ URL, Namespace string }
		}
	}
	if err := json.Unmarshal([]byte(cfgText), &cfg); err != nil {
		t.Fatalf("CLUSTER_READ_JSON %q: %v", cfgText, err)
	}
	if len(cfg.Cells) != 1 || cfg.Cells[0] != "test-control/work" || cfg.AdmissionPolicy != "test-control-qualification-cluster-read-binding" || cfg.ClusterRole != role || cfg.MCPTokenSecret != "mcp-token" || cfg.Target.MCP.Namespace != "monitoring" {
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

// The read role covers every resource of a listed group, so groups that are
// empty, wildcards or hold secret material are refused at render, and so are
// bare cell names and a switched-off feature that still lists cells.
func TestChartClusterReadValidation(t *testing.T) {
	requireHelm(t)
	build := func(mutate func(cr map[string]any)) map[string]any {
		values := databaseValues()
		cr := map[string]any{"enabled": true, "cells": []any{"test-control/work"}}
		mutate(cr)
		values["clusterRead"] = cr
		return values
	}
	if _, _, err := renderChart(t, build(func(map[string]any) {})); err != nil {
		t.Fatalf("valid values refused: %v", err)
	}
	for name, tc := range map[string]struct {
		mutate func(map[string]any)
		want   string
	}{
		"core group":       {func(cr map[string]any) { cr["extraApiGroups"] = []any{""} }, "extraApiGroups"},
		"wildcard":         {func(cr map[string]any) { cr["extraApiGroups"] = []any{"*"} }, "extraApiGroups"},
		"wildcard suffix":  {func(cr map[string]any) { cr["extraApiGroups"] = []any{"*.io"} }, "extraApiGroups"},
		"external secrets": {func(cr map[string]any) { cr["extraApiGroups"] = []any{"external-secrets.io"} }, "extraApiGroups"},
		"cert-manager":     {func(cr map[string]any) { cr["extraApiGroups"] = []any{"cert-manager.io"} }, "extraApiGroups"},
		"bare cell":        {func(cr map[string]any) { cr["cells"] = []any{"work"} }, "<namespace>/<name>"},
		"too many cells": {func(cr map[string]any) {
			var cells []any
			for i := 0; i < 17; i++ {
				cells = append(cells, "ns/c"+strings.Repeat("a", i+1))
			}
			cr["cells"] = cells
		}, "more than 16"},
		"mcp without namespace": {func(cr map[string]any) {
			cr["grafanaMCP"] = map[string]any{"url": "http://mcp.monitoring.svc.cluster.local:8000", "port": 8000}
		}, "grafanaMCP"},
		"http server": {func(cr map[string]any) {
			cr["target"] = map[string]any{"server": "http://kubernetes.default.svc.cluster.local", "apiServerPort": 6443}
		}, "https://"},
		"bad port": {func(cr map[string]any) {
			cr["target"] = map[string]any{"server": "https://kubernetes.default.svc.cluster.local:443", "apiServerPort": 0}
		}, "apiServerPort"},
		"off with cells": {func(cr map[string]any) { cr["enabled"] = false }, "still listed"},
	} {
		if _, _, err := renderChart(t, build(tc.mutate)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want a render failure mentioning %q, got %v", name, tc.want, err)
		}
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

// TestClusterReadBindingPolicyOnAPIServer installs the rendered cluster read
// policy on a local API server and evaluates its CEL as the controller (and as
// other users) against allowed and denied ClusterRoleBindings. The policy is
// what stops the controller, which may create bindings, from binding anything
// but the read-only role, so each way around it is a case.
func TestClusterReadBindingPolicyOnAPIServer(t *testing.T) {
	if os.Getenv("APC_HELM_TEST") != "true" || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set APC_HELM_TEST=true with Helm installed and KUBEBUILDER_ASSETS for a local API server")
	}
	const (
		policy = "test-control-qualification-cluster-read-binding"
		role   = "test-control-qualification-cluster-read"
		sa     = "system:serviceaccount:test-control:controller"
		good   = "apc-0123456789abcdef0123456789abcdef"
	)
	values := admissionValues()
	values["clusterRead"] = map[string]any{"enabled": true, "cells": []any{"test-control/work"}}
	var objs []*unstructured.Unstructured
	for _, o := range renderAdmission(t, values) {
		if o.GetName() == policy {
			objs = append(objs, o)
		}
	}
	if len(objs) != 2 {
		t.Fatalf("rendered %d cluster read policy objects, want the policy and its binding", len(objs))
	}
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	}()
	sch := runtime.NewScheme()
	_ = scheme.AddToScheme(sch)
	as := func(user string) client.Client {
		c := rest.CopyConfig(cfg)
		if user != "" {
			// The group lets the request through authorization, so only
			// admission decides; the policy sees the impersonated user name.
			c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters"}}
		}
		cl, err := client.New(c, client.Options{Scheme: sch})
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}
	admin, controller := as(""), as(sa)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	for _, o := range objs {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatalf("install %s %s: %v", o.GetKind(), o.GetName(), err)
		}
	}
	binding := func(name, roleName, ns string, subjectName string) *rbacv1.ClusterRoleBinding {
		return &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: roleName},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: subjectName, Namespace: ns}},
		}
	}
	valid := func() *rbacv1.ClusterRoleBinding { return binding(good+"-cluster-read", role, good, "cluster-read") }
	// The binding takes effect after a moment: wait for the first refusal.
	for {
		err := controller.Create(ctx, binding("probe", "cluster-admin", good, "cluster-read"))
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), policy) {
			break
		}
		if err == nil {
			_ = admin.Delete(ctx, binding("probe", "cluster-admin", good, "cluster-read"))
		}
		if ctx.Err() != nil {
			t.Fatalf("policy never took effect: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	denied := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil {
			t.Fatal("allowed")
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refused for the wrong reason, want %q: %v", want, err)
		}
	}
	const (
		wrongRole    = "may only bind or unbind the read-only"
		wrongSubject = "exactly one cluster-read ServiceAccount in a project namespace"
		wrongName    = "named after its project namespace"
	)
	creates := []struct {
		name string
		obj  func() *rbacv1.ClusterRoleBinding
		want string
	}{
		{"cluster-admin", func() *rbacv1.ClusterRoleBinding {
			return binding(good+"-cluster-read", "cluster-admin", good, "cluster-read")
		}, wrongRole},
		{"the controller's own role", func() *rbacv1.ClusterRoleBinding {
			return binding(good+"-cluster-read", "test-control-controller", good, "cluster-read")
		}, wrongRole},
		{"two subjects", func() *rbacv1.ClusterRoleBinding {
			b := valid()
			b.Subjects = append(b.Subjects, rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "cluster-read", Namespace: "apc-fedcba9876543210fedcba9876543210"})
			return b
		}, wrongSubject},
		{"no subject", func() *rbacv1.ClusterRoleBinding { b := valid(); b.Subjects = nil; return b }, wrongSubject},
		{"another ServiceAccount name", func() *rbacv1.ClusterRoleBinding {
			return binding(good+"-cluster-read", role, good, "worker")
		}, wrongSubject},
		{"a user subject", func() *rbacv1.ClusterRoleBinding {
			b := valid()
			b.Subjects = []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "cluster-read"}}
			return b
		}, wrongSubject},
		{"a namespace outside the apc- family", func() *rbacv1.ClusterRoleBinding {
			return binding("kube-system-cluster-read", role, "kube-system", "cluster-read")
		}, wrongSubject},
		{"an apc- prefix is not enough", func() *rbacv1.ClusterRoleBinding {
			return binding("apc-hub-cluster-read", role, "apc-hub", "cluster-read")
		}, wrongSubject},
		{"a non-hex character", func() *rbacv1.ClusterRoleBinding {
			ns := "apc-0123456789abcdef0123456789abcdeg"
			return binding(ns+"-cluster-read", role, ns, "cluster-read")
		}, wrongSubject},
		{"a longer namespace", func() *rbacv1.ClusterRoleBinding {
			ns := good + "0"
			return binding(ns+"-cluster-read", role, ns, "cluster-read")
		}, wrongSubject},
		{"a binding name that is not the namespace's", func() *rbacv1.ClusterRoleBinding {
			return binding("anything", role, good, "cluster-read")
		}, wrongName},
	}
	for _, tc := range creates {
		t.Run("controller create "+tc.name, func(t *testing.T) {
			err := controller.Create(ctx, tc.obj())
			denied(t, err, tc.want)
			if !apierrors.IsForbidden(err) {
				t.Fatalf("not a Forbidden refusal: %v", err)
			}
		})
	}
	t.Run("controller create without a subject namespace", func(t *testing.T) {
		// The API server's own validation may refuse this first; either way
		// nothing is created.
		b := binding(good+"-cluster-read", role, "", "cluster-read")
		if err := controller.Create(ctx, b); err == nil {
			t.Fatal("allowed")
		}
		if err := admin.Get(ctx, client.ObjectKey{Name: b.Name}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
			t.Fatalf("binding exists: %v", err)
		}
	})

	t.Run("controller create and delete of the one allowed shape", func(t *testing.T) {
		if err := controller.Create(ctx, valid()); err != nil {
			t.Fatalf("the allowed binding was refused: %v", err)
		}
		if err := controller.Delete(ctx, valid()); err != nil {
			t.Fatalf("deleting its own binding was refused: %v", err)
		}
	})
	t.Run("controller update", func(t *testing.T) {
		if err := controller.Create(ctx, valid()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = admin.Delete(ctx, valid()) }()
		cur := &rbacv1.ClusterRoleBinding{}
		if err := admin.Get(ctx, client.ObjectKey{Name: valid().Name}, cur); err != nil {
			t.Fatal(err)
		}
		cur.Subjects = append(cur.Subjects, rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "cluster-read", Namespace: "apc-fedcba9876543210fedcba9876543210"})
		err := controller.Update(ctx, cur)
		denied(t, err, "never edits one")
		if !apierrors.IsForbidden(err) {
			t.Fatalf("not a Forbidden refusal: %v", err)
		}
		// An update that changes nothing the policy checks is refused too.
		cur.Subjects = cur.Subjects[:1]
		cur.Labels = map[string]string{"x": "y"}
		denied(t, controller.Update(ctx, cur), "never edits one")
	})
	t.Run("controller delete of an unrelated binding", func(t *testing.T) {
		other := binding("unrelated", "view", "default", "somebody")
		if err := admin.Create(ctx, other); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = admin.Delete(ctx, other) }()
		err := controller.Delete(ctx, other)
		denied(t, err, wrongRole)
		if err := admin.Get(ctx, client.ObjectKey{Name: "unrelated"}, &rbacv1.ClusterRoleBinding{}); err != nil {
			t.Fatalf("unrelated binding is gone: %v", err)
		}
	})
	t.Run("other users are not matched", func(t *testing.T) {
		for _, user := range []string{"", "system:serviceaccount:elsewhere:controller", "system:serviceaccount:test-control:other"} {
			c := as(user)
			b := binding("not-ours", "cluster-admin", "default", "somebody")
			if err := c.Create(ctx, b); err != nil {
				t.Fatalf("user %q was held to the controller's policy: %v", user, err)
			}
			if err := c.Delete(ctx, b); err != nil {
				t.Fatalf("user %q delete: %v", user, err)
			}
		}
	})
}
