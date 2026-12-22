package controller

import (
	"context"
	"encoding/json"
	"errors"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"strings"
	"testing"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/network"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	testClusterReadRole   = "control-apc-cluster-read"
	testClusterReadPolicy = "control-cluster-read-binding"
)

func testClusterRead(cells ...string) *ClusterReadConfig {
	return &ClusterReadConfig{
		Cells:           cells,
		ClusterRole:     testClusterReadRole,
		AdmissionPolicy: testClusterReadPolicy,
		Target: network.ClusterReadTarget{
			Server:        "https://kubernetes.default.svc.cluster.local:443",
			APIServerPort: 6443,
			MCP:           &network.MCPTarget{URL: "http://mcp.monitoring.svc.cluster.local:8000", Namespace: "monitoring", Selector: map[string]string{"app": "mcp"}, Port: 8000},
		},
		MCPTokenSecret: "mcp-token",
	}
}

// seedClusterReadGuard installs the admission policy and its Deny binding the
// controller insists on before it grants anything.
func seedClusterReadGuard(t *testing.T, r *Reconciler) {
	t.Helper()
	// Typed objects: the fake client's scheme knows these kinds, and its
	// managed-fields tracker refuses unstructured copies of them.
	fail := admissionregistrationv1.Fail
	pol := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: testClusterReadPolicy},
		Spec:       admissionregistrationv1.ValidatingAdmissionPolicySpec{FailurePolicy: &fail},
	}
	bind := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: testClusterReadPolicy},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        testClusterReadPolicy,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		},
	}
	for _, o := range []client.Object{pol, bind} {
		if err := r.Create(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
}

func seedMCPToken(t *testing.T, r *Reconciler) {
	t.Helper()
	seedClusterReadGuard(t, r)
	if err := r.Create(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "mcp-token", Namespace: "control"}, Data: map[string][]byte{"token": []byte("t0k")}}); err != nil {
		t.Fatal(err)
	}
}

func clusterReadSandboxSpec(t *testing.T, r *Reconciler, w *api.ProjectWorkspace) map[string]any {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(sandboxGVK)
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: namespace(w), Name: "project"}, u); err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(u.Object, "spec", "podTemplate", "spec")
	return spec
}

func clusterReadBinding(r *Reconciler, w *api.ProjectWorkspace) (*rbacv1.ClusterRoleBinding, error) {
	b := &rbacv1.ClusterRoleBinding{}
	return b, r.Get(context.Background(), types.NamespacedName{Name: clusterReadBindingName(w)}, b)
}

func clusterReadPolicyObject(r *Reconciler, w *api.ProjectWorkspace) (*unstructured.Unstructured, error) {
	p := &unstructured.Unstructured{}
	p.SetGroupVersionKind(ciliumPolicyGVK)
	return p, r.Get(context.Background(), types.NamespacedName{Namespace: namespace(w), Name: network.ClusterReadPolicyName}, p)
}

func TestClusterReadOffByDefault(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("binding without the feature: %v", err)
	}
	if _, err := clusterReadPolicyObject(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("policy without the feature: %v", err)
	}
	spec := clusterReadSandboxSpec(t, r, w)
	if spec["serviceAccountName"] != "worker" {
		t.Fatalf("service account %v", spec["serviceAccountName"])
	}
	if strings.Contains(sandboxJSON(t, spec), "cluster-read") {
		t.Fatal("cluster read leaked into a cell that did not ask for it")
	}
}

func sandboxJSON(t *testing.T, spec map[string]any) string {
	t.Helper()
	return strings.ReplaceAll(fmtAny(spec), "\n", " ")
}

func TestClusterReadListedCellGetsExactlyTheReadRole(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	b, err := clusterReadBinding(r, w)
	if err != nil {
		t.Fatal(err)
	}
	if b.RoleRef != (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: testClusterReadRole}) {
		t.Fatalf("roleRef %+v", b.RoleRef)
	}
	if len(b.Subjects) != 1 || b.Subjects[0] != (rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "cluster-read", Namespace: namespace(w)}) {
		t.Fatalf("subjects %+v", b.Subjects)
	}
	if b.Labels[api.OwnerLabel] != string(w.UID) {
		t.Fatal("binding missing owner label")
	}
	var all rbacv1.ClusterRoleBindingList
	if err := r.List(ctx, &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Items) != 1 {
		t.Fatalf("%d cluster bindings", len(all.Items))
	}
	sa := &corev1.ServiceAccount{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "cluster-read"}, sa); err != nil {
		t.Fatal(err)
	}
	if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Fatal("cluster-read ServiceAccount automounts its token")
	}

	// The policy opens the API server, the MCP pods and two DNS names, for the worker only.
	p, err := clusterReadPolicyObject(r, w)
	if err != nil {
		t.Fatal(err)
	}
	sel, _, _ := unstructured.NestedMap(p.Object, "spec", "endpointSelector", "matchLabels")
	if sel["projects.agentwork.dev/role"] != "worker" {
		t.Fatalf("policy selects %v", sel)
	}
	egress, _, _ := unstructured.NestedSlice(p.Object, "spec", "egress")
	if len(egress) != 3 {
		t.Fatalf("egress rules %v", egress)
	}
	if text := fmtAny(egress); !strings.Contains(text, "kube-apiserver") || !strings.Contains(text, "mcp.monitoring.svc.cluster.local") || !strings.Contains(text, "kubernetes.default.svc.cluster.local") || strings.Contains(text, "0.0.0.0") {
		t.Fatalf("egress %s", text)
	}

	// The worker runs as cluster-read with a projected one-hour token.
	spec := clusterReadSandboxSpec(t, r, w)
	if spec["serviceAccountName"] != "cluster-read" || spec["automountServiceAccountToken"] != false {
		t.Fatalf("pod identity %v %v", spec["serviceAccountName"], spec["automountServiceAccountToken"])
	}
	text := fmtAny(spec)
	for _, want := range []string{`"expirationSeconds":3600`, "kube-root-ca.crt", "KUBECONFIG", "/run/cluster-read/kubeconfig", "GLOVECELL_GRAFANA_MCP_URL", "NO_PROXY", "no_proxy", "cluster-read-mcp"} {
		if !strings.Contains(text, want) {
			t.Fatalf("pod spec lacks %q:\n%s", want, text)
		}
	}
	tok := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "cluster-read-mcp"}, tok); err != nil || string(tok.Data["token"]) != "t0k" {
		t.Fatalf("MCP token copy %v %v", tok.Data, err)
	}

	// A second pass changes nothing and does not fail on drift.
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal("second reconcile", err)
	}
}

func TestClusterReadUnlistedCellGetsNothing(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/some-other-cell")
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("binding for an unlisted cell: %v", err)
	}
	if _, err := clusterReadPolicyObject(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("policy for an unlisted cell: %v", err)
	}
	if spec := clusterReadSandboxSpec(t, r, w); spec["serviceAccountName"] != "worker" {
		t.Fatalf("service account %v", spec["serviceAccountName"])
	}
}

func TestClusterReadRevokedWhenCellIsUnlistedAndOnRemoval(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	// Unlisting revokes at once; the pod keeps its old shape, so the
	// controller asks for the cell to be recreated.
	r.Config.ClusterRead = testClusterRead()
	err := r.ensure(ctx, w)
	if !errors.Is(err, errClusterReadRecreate) {
		t.Fatalf("want recreate error, got %v", err)
	}
	if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("binding survived unlisting: %v", err)
	}
	if _, err := clusterReadPolicyObject(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("policy survived unlisting: %v", err)
	}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "cluster-read-mcp"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("MCP token copy survived unlisting: %v", err)
	}

	// Removal revokes before it reports anything else.
	r.Config.ClusterRead = testClusterRead("control/project")
	r.Config.ClusterRead.Cells = []string{"control/project"}
	if err := r.revokeClusterRead(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureClusterReadBinding(ctx, w, testClusterReadRole); err != nil {
		t.Fatal(err)
	}
	_ = r.remove(ctx, w)
	if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("binding survived removal: %v", err)
	}
}

func TestClusterReadTurnedOnForAnExistingCellAsksForRecreate(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); !errors.Is(err, errClusterReadRecreate) {
		t.Fatalf("want recreate error, got %v", err)
	}
	if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("access granted to a pod that cannot use it: %v", err)
	}
}

func TestClusterReadRefusesAnUnownedBinding(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	foreign := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: clusterReadBindingName(w)}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}}
	if err := r.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	if err := r.ensure(ctx, w); err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("want ownership refusal, got %v", err)
	}
	got, _ := clusterReadBinding(r, w)
	if got.RoleRef.Name != "cluster-admin" {
		t.Fatal("controller rewrote a binding it does not own")
	}
}

func TestClusterReadRepointsAStaleRole(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	b, _ := clusterReadBinding(r, w)
	b.Subjects = append(b.Subjects, rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "intruder", Namespace: "elsewhere"})
	if err := r.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	b, _ = clusterReadBinding(r, w)
	if len(b.Subjects) != 1 || b.Subjects[0].Name != "cluster-read" {
		t.Fatalf("extra subject survived: %+v", b.Subjects)
	}
}

// RBAC and the admission policy both forbid editing a binding, so a drifted
// binding is deleted and created again; the update verb is never used.
func TestClusterReadSubjectDriftIsDeleteAndRecreate(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	b, _ := clusterReadBinding(r, w)
	b.Subjects[0].Namespace = "elsewhere"
	if err := r.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	guard := &forbidBindingUpdate{Client: r.Client}
	r.Client = guard
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if len(guard.updates) != 0 {
		t.Fatalf("controller edited a binding: %v", guard.updates)
	}
	b, _ = clusterReadBinding(r, w)
	if len(b.Subjects) != 1 || b.Subjects[0].Namespace != namespace(w) {
		t.Fatalf("subjects not restored: %+v", b.Subjects)
	}
}

// forbidBindingUpdate refuses ClusterRoleBinding updates, as the controller's
// RBAC does, and records the attempt.
type forbidBindingUpdate struct {
	client.Client
	updates []string
}

func (f *forbidBindingUpdate) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*rbacv1.ClusterRoleBinding); ok {
		f.updates = append(f.updates, obj.GetName())
		return apierrors.NewForbidden(schema.GroupResource{Resource: "clusterrolebindings"}, obj.GetName(), errors.New("update is not granted"))
	}
	return f.Client.Update(ctx, obj, opts...)
}

// A same-named ProjectWorkspace in another namespace is not the listed cell.
func TestClusterReadKeyIncludesTheNamespace(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if !r.usesClusterRead(w) {
		t.Fatal("the listed cell is not recognised")
	}
	// ProjectWorkspace has no generated DeepCopy; a value copy is enough
	// because only scalar metadata fields change.
	copied := *w
	other := &copied
	other.Namespace = "elsewhere"
	other.UID = types.UID("aaaaaaaa-1234-1234-1234-123456789012")
	if r.usesClusterRead(other) {
		t.Fatal("a same-named workspace in another namespace inherits the grant")
	}
	// The listed cell still reconciles, and listing only the other
	// namespace's cell takes the grant away from this one.
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	r.Config.ClusterRead = testClusterRead("elsewhere/project")
	if r.usesClusterRead(w) {
		t.Fatal("a bare name or another namespace matched")
	}
}

func TestClusterReadFailsClosedWithoutTheAdmissionGuard(t *testing.T) {
	for name, mutate := range map[string]func(*testing.T, *Reconciler){
		"no policy and no binding": func(*testing.T, *Reconciler) {},
		"binding only": func(t *testing.T, r *Reconciler) {
			bind := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: testClusterReadPolicy},
				Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName:        testClusterReadPolicy,
					ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
				},
			}
			if err := r.Create(context.Background(), bind); err != nil {
				t.Fatal(err)
			}
		},
		"audit-only binding": func(t *testing.T, r *Reconciler) {
			seedClusterReadGuard(t, r)
			b := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
			if err := r.Get(context.Background(), types.NamespacedName{Name: testClusterReadPolicy}, b); err != nil {
				t.Fatal(err)
			}
			b.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Audit}
			if err := r.Update(context.Background(), b); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r, w, _ := fixture(t)
			r.Config.ClusterRead = testClusterRead("control/project")
			if err := r.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "mcp-token", Namespace: "control"}, Data: map[string][]byte{"token": []byte("t0k")}}); err != nil {
				t.Fatal(err)
			}
			mutate(t, r)
			if err := r.ensure(ctx, w); err == nil || !strings.Contains(err.Error(), "cluster read refused") {
				t.Fatalf("want refusal, got %v", err)
			}
			if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
				t.Fatalf("binding granted without the guard: %v", err)
			}
		})
	}
}

func TestClusterReadRevokeDeletesTheServiceAccount(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	r.Config.ClusterRead = testClusterRead()
	if err := r.ensure(ctx, w); !errors.Is(err, errClusterReadRecreate) {
		t.Fatalf("want recreate error, got %v", err)
	}
	for name, obj := range map[string]client.Object{"ServiceAccount": &corev1.ServiceAccount{}, "ConfigMap": &corev1.ConfigMap{}} {
		key := types.NamespacedName{Namespace: namespace(w), Name: "cluster-read"}
		if err := r.Get(ctx, key, obj); !apierrors.IsNotFound(err) {
			t.Fatalf("%s survived revocation: %v", name, err)
		}
	}
}

func TestClusterReadStartupSweepDeletesOrphans(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	orphan := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "apc-gone-cluster-read", Labels: map[string]string{api.OwnerLabel: "deleted-uid", clusterReadBindingTag: "true"}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: testClusterReadRole},
	}
	unrelated := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "someone-else"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "view"}}
	for _, o := range []client.Object{orphan, unrelated} {
		if err := r.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.SweepClusterRead(ctx); err != nil {
		t.Fatal(err)
	}
	var all rbacv1.ClusterRoleBindingList
	if err := r.List(ctx, &all); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, b := range all.Items {
		got[b.Name] = true
	}
	if got["apc-gone-cluster-read"] || !got["someone-else"] || !got[clusterReadBindingName(w)] {
		t.Fatalf("after the sweep: %v", got)
	}
	// Unlisting the cell makes its binding an orphan too.
	r.Config.ClusterRead = testClusterRead()
	if err := r.SweepClusterRead(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("binding of an unlisted cell survived the sweep: %v", err)
	}
}

func TestClusterReadFailsClosedWithoutACiliumPolicy(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	useServiceProxy(r)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); err == nil {
		t.Fatal("cluster read enabled on a provider that cannot scope it")
	}
	if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("binding created anyway: %v", err)
	}
}

func TestClusterReadMissingTokenSourceGrantsNothing(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Config.ClusterRead = testClusterRead("control/project")
	seedClusterReadGuard(t, r)
	if err := r.ensure(ctx, w); err == nil {
		t.Fatal("expected the missing MCP token Secret to block")
	}
	if _, err := clusterReadBinding(r, w); !apierrors.IsNotFound(err) {
		t.Fatalf("binding granted before the cell was ready: %v", err)
	}
}

func TestValidateClusterRead(t *testing.T) {
	good := func() *ClusterReadConfig { return testClusterRead("control/work") }
	if err := validateClusterRead(nil); err != nil {
		t.Fatal(err)
	}
	if err := validateClusterRead(good()); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*ClusterReadConfig){
		"no role":           func(c *ClusterReadConfig) { c.ClusterRole = "" },
		"no policy":         func(c *ClusterReadConfig) { c.AdmissionPolicy = "" },
		"bare cell name":    func(c *ClusterReadConfig) { c.Cells = []string{"work"} },
		"empty namespace":   func(c *ClusterReadConfig) { c.Cells = []string{"/work"} },
		"nested path":       func(c *ClusterReadConfig) { c.Cells = []string{"a/b/c"} },
		"bad cell":          func(c *ClusterReadConfig) { c.Cells = []string{"control/Not_A_Name"} },
		"duplicate cell":    func(c *ClusterReadConfig) { c.Cells = []string{"x/a", "x/a"} },
		"too many cells":    func(c *ClusterReadConfig) { c.Cells = make([]string, 17) },
		"http server":       func(c *ClusterReadConfig) { c.Target.Server = "http://kubernetes.default.svc.cluster.local" },
		"short server name": func(c *ClusterReadConfig) { c.Target.Server = "https://kubernetes" },
		"no port":           func(c *ClusterReadConfig) { c.Target.APIServerPort = 0 },
		"broad cidr":        func(c *ClusterReadConfig) { c.Target.APIServerCIDRs = []string{"10.0.0.0/8"} },
		"everything":        func(c *ClusterReadConfig) { c.Target.APIServerCIDRs = []string{"0.0.0.0/0"} },
		"mcp no selector":   func(c *ClusterReadConfig) { c.Target.MCP.Selector = nil },
		"mcp short name":    func(c *ClusterReadConfig) { c.Target.MCP.URL = "http://mcp:8000" },
		"token without mcp": func(c *ClusterReadConfig) { c.Target.MCP = nil },
		"namespace selector": func(c *ClusterReadConfig) {
			c.Target.MCP.Selector = map[string]string{"io.kubernetes.pod.namespace": "x"}
		},
	} {
		c := good()
		mutate(c)
		if err := validateClusterRead(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := good()
	c.Target.APIServerCIDRs = []string{"192.0.2.10/32"}
	if err := validateClusterRead(c); err != nil {
		t.Fatalf("single host rejected: %v", err)
	}
}

// fmtAny renders a value as compact JSON for substring checks.
func fmtAny(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// Cell telemetry already sets NO_PROXY=proxy. Cluster read keeps it first and
// the two settings must not read as drift of each other, in either order of
// switching.
func TestClusterReadCoexistsWithCellTelemetry(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	r.Network = provider{network.Cilium{Telemetry: testScraper}}
	r.Config.ClusterRead = testClusterRead("control/project")
	seedMCPToken(t, r)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal("second reconcile", err)
	}
	text := fmtAny(clusterReadSandboxSpec(t, r, w))
	if !strings.Contains(text, `"name":"NO_PROXY","value":"proxy,kubernetes.default.svc.cluster.local,mcp.monitoring.svc.cluster.local"`) {
		t.Fatalf("NO_PROXY not merged:\n%s", text)
	}
	if strings.Count(text, `"name":"NO_PROXY"`) != 1 {
		t.Fatalf("duplicate NO_PROXY:\n%s", text)
	}
}
