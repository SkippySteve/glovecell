package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/network"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Opt-in per-cell cluster read (docs/cluster-read.md). Off unless the
// installation sets clusterRead.enabled AND names the cell in
// clusterRead.cells. A listed cell gets:
//
//   - ServiceAccount cluster-read in its namespace, bound by a
//     ClusterRoleBinding to the read-only ClusterRole the chart installs
//     (get, list and watch only; no Secrets, no pods/log, no exec);
//   - a one-hour projected token and a kubeconfig in its worker, plus
//     KUBECONFIG, so kubectl works with no further setup;
//   - CiliumNetworkPolicy cluster-read: the API server and, when configured,
//     one read-only MCP service, plus DNS for those two names, for the worker
//     only;
//   - optionally a copy of the MCP bearer token.
//
// The list lives in the installation's values, never in the ProjectWorkspace,
// and names each cell as <namespace>/<name>, so neither editing a cell nor
// creating a same-named one in another namespace can widen it. The worker's pod specification
// carries the feature (a different ServiceAccount, a volume), so it is fixed
// at creation like the session hub: a cell listed or unlisted later is
// revoked at once, and the controller says to recreate it.
const (
	clusterReadAccount    = "cluster-read"
	clusterReadConfigMap  = "cluster-read"
	clusterReadMCPSecret  = "cluster-read-mcp"
	clusterReadDir        = "/run/cluster-read"
	clusterReadMCPDir     = "/run/cluster-read-mcp"
	clusterReadBindingTag = "projects.agentwork.dev/cluster-read"
	clusterReadVolume     = "cluster-read"
	clusterReadMCPVolume  = "cluster-read-mcp"
	// ClusterReadTokenSeconds is the projected token lifetime. The kubelet
	// refreshes the file before it expires.
	ClusterReadTokenSeconds = 3600
)

// ClusterReadConfig is the installation's cluster read setting
// (CLUSTER_READ_JSON). A nil config means the feature is off.
type ClusterReadConfig struct {
	// Cells are the ProjectWorkspaces that get cluster read, each written
	// <namespace>/<name>. A bare name is refused: names are only unique
	// within a namespace.
	Cells []string `json:"cells"`
	// ClusterRole is the read-only ClusterRole the chart installs.
	ClusterRole string `json:"clusterRole"`
	// AdmissionPolicy names the ValidatingAdmissionPolicy and its binding
	// (same name) that confine the controller's ClusterRoleBinding writes.
	// The controller grants nothing while either is missing.
	AdmissionPolicy string `json:"admissionPolicy"`
	// Target is what the cell's worker may reach.
	Target network.ClusterReadTarget `json:"target"`
	// MCPTokenSecret names a Secret in the control namespace whose "token"
	// key is copied into each listed cell for the MCP service. Empty: none.
	MCPTokenSecret string `json:"mcpTokenSecret,omitempty"`
}

// Validate checks the setting; a nil config is valid (feature off).
func (c *ClusterReadConfig) Validate() error { return validateClusterRead(c) }

func validateClusterRead(c *ClusterReadConfig) error {
	if c == nil {
		return nil
	}
	if len(c.Cells) > 16 {
		return errors.New("cluster read lists more than 16 cells")
	}
	seen := map[string]bool{}
	for _, cell := range c.Cells {
		ns, name, ok := strings.Cut(cell, "/")
		if !ok {
			return fmt.Errorf("cluster read cell %q must be written <namespace>/<name>", cell)
		}
		for _, part := range []string{ns, name} {
			if errs := validation.IsDNS1123Label(part); len(errs) > 0 {
				return fmt.Errorf("cluster read cell %q invalid: %s", cell, strings.Join(errs, "; "))
			}
		}
		if seen[cell] {
			return fmt.Errorf("cluster read cell %q listed twice", cell)
		}
		seen[cell] = true
	}
	if errs := validation.IsDNS1123Subdomain(c.AdmissionPolicy); c.AdmissionPolicy == "" || len(errs) > 0 {
		return errors.New("cluster read admissionPolicy must be a valid policy name")
	}
	if errs := validation.IsDNS1123Subdomain(c.ClusterRole); c.ClusterRole == "" || len(errs) > 0 {
		return errors.New("cluster read clusterRole must be a valid ClusterRole name")
	}
	if err := c.Target.Validate(); err != nil {
		return err
	}
	if c.MCPTokenSecret != "" {
		if c.Target.MCP == nil {
			return errors.New("cluster read mcpTokenSecret needs an mcp target")
		}
		if errs := validation.IsDNS1123Subdomain(c.MCPTokenSecret); len(errs) > 0 {
			return errors.New("cluster read mcpTokenSecret is not a valid Secret name")
		}
	}
	return nil
}

func (r *Reconciler) usesClusterRead(w *api.ProjectWorkspace) bool {
	c := r.Config.ClusterRead
	return c != nil && slices.Contains(c.Cells, w.Namespace+"/"+w.Name)
}

var admissionPolicyGVK = schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingAdmissionPolicy"}
var admissionPolicyBindingGVK = schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1", Kind: "ValidatingAdmissionPolicyBinding"}

// requireClusterReadGuard fails closed: the controller holds create on
// ClusterRoleBindings only because an admission policy confines it to the
// read-only role. Without the policy and a Deny binding (not yet installed,
// or deleted by hand) it must grant nothing.
func (r *Reconciler) requireClusterReadGuard(ctx context.Context, c *ClusterReadConfig) error {
	pol := &unstructured.Unstructured{}
	pol.SetGroupVersionKind(admissionPolicyGVK)
	if err := r.Get(ctx, client.ObjectKey{Name: c.AdmissionPolicy}, pol); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("cluster read refused: admission policy %s is missing", c.AdmissionPolicy)
		}
		return err
	}
	if pol.GetDeletionTimestamp() != nil {
		return fmt.Errorf("cluster read refused: admission policy %s is being deleted", c.AdmissionPolicy)
	}
	if fp, _, _ := unstructured.NestedString(pol.Object, "spec", "failurePolicy"); fp != "Fail" {
		return fmt.Errorf("cluster read refused: admission policy %s does not fail closed", c.AdmissionPolicy)
	}
	b := &unstructured.Unstructured{}
	b.SetGroupVersionKind(admissionPolicyBindingGVK)
	if err := r.Get(ctx, client.ObjectKey{Name: c.AdmissionPolicy}, b); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("cluster read refused: admission policy binding %s is missing", c.AdmissionPolicy)
		}
		return err
	}
	if b.GetDeletionTimestamp() != nil {
		return fmt.Errorf("cluster read refused: admission policy binding %s is being deleted", c.AdmissionPolicy)
	}
	if name, _, _ := unstructured.NestedString(b.Object, "spec", "policyName"); name != c.AdmissionPolicy {
		return fmt.Errorf("cluster read refused: admission policy binding %s does not name policy %s", c.AdmissionPolicy, c.AdmissionPolicy)
	}
	actions, _, _ := unstructured.NestedStringSlice(b.Object, "spec", "validationActions")
	if !slices.Contains(actions, "Deny") {
		return fmt.Errorf("cluster read refused: admission policy binding %s does not deny", c.AdmissionPolicy)
	}
	return nil
}

func clusterReadBindingName(w *api.ProjectWorkspace) string {
	return namespace(w) + "-cluster-read"
}

// clusterReadKubeconfig is the worker's kubeconfig: the projected token and
// CA, read from files so a refreshed token is picked up without a restart.
func clusterReadKubeconfig(server string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: cluster
  cluster:
    server: %s
    certificate-authority: %s/ca.crt
users:
- name: cluster-read
  user:
    tokenFile: %s/token
contexts:
- name: cluster-read
  context:
    cluster: cluster
    user: cluster-read
current-context: cluster-read
`, server, clusterReadDir, clusterReadDir)
}

// addClusterRead gives the worker pod its cluster-read identity and files. It
// runs before the session hub copies the workspace container, so agents the
// hub launches get the same files.
func addClusterRead(spec *corev1.PodSpec, c *ClusterReadConfig) {
	spec.ServiceAccountName = clusterReadAccount
	spec.Volumes = append(spec.Volumes, corev1.Volume{Name: clusterReadVolume, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: int32p(0440),
		Sources: []corev1.VolumeProjection{
			{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: int64p(ClusterReadTokenSeconds)}},
			{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "kube-root-ca.crt"}, Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}}},
			{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: clusterReadConfigMap}, Items: []corev1.KeyToPath{{Key: "kubeconfig", Path: "kubeconfig"}}}},
		},
	}}})
	worker := &spec.Containers[0]
	worker.VolumeMounts = append(worker.VolumeMounts, corev1.VolumeMount{Name: clusterReadVolume, MountPath: clusterReadDir, ReadOnly: true})
	hosts := []string{c.Target.ServerHost()}
	worker.Env = append(worker.Env, corev1.EnvVar{Name: "KUBECONFIG", Value: clusterReadDir + "/kubeconfig"})
	if m := c.Target.MCP; m != nil {
		hosts = append(hosts, m.Host())
		worker.Env = append(worker.Env, corev1.EnvVar{Name: "GLOVECELL_GRAFANA_MCP_URL", Value: m.URL})
		if c.MCPTokenSecret != "" {
			spec.Volumes = append(spec.Volumes, corev1.Volume{Name: clusterReadMCPVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: clusterReadMCPSecret, Optional: boolp(true), DefaultMode: int32p(0440)}}})
			worker.VolumeMounts = append(worker.VolumeMounts, corev1.VolumeMount{Name: clusterReadMCPVolume, MountPath: clusterReadMCPDir, ReadOnly: true})
			worker.Env = append(worker.Env, corev1.EnvVar{Name: "GLOVECELL_GRAFANA_MCP_TOKEN_FILE", Value: clusterReadMCPDir + "/token"})
		}
	}
	// These two destinations are reached directly, not through the cell's
	// inspecting proxy (which would refuse them): the network policy allows
	// exactly them. Cell telemetry already sets NO_PROXY=proxy; its value
	// stays first and the hosts follow it.
	noProxy := strings.Join(hosts, ",")
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		merged := false
		for i := range worker.Env {
			if worker.Env[i].Name == name && worker.Env[i].ValueFrom == nil {
				worker.Env[i].Value += "," + noProxy
				merged = true
			}
		}
		if !merged {
			worker.Env = append(worker.Env, corev1.EnvVar{Name: name, Value: noProxy})
		}
	}
}

// ensureClusterRead grants or revokes the cell's cluster read to match the
// installation. It runs before the project objects, so a revocation never
// waits for an unrelated step. Grant order: files and network first, the
// binding last. Revoke order: the binding first.
func (r *Reconciler) ensureClusterRead(ctx context.Context, w *api.ProjectWorkspace) error {
	c := r.Config.ClusterRead
	if c == nil {
		return nil
	}
	want := r.usesClusterRead(w)
	mismatch, err := r.clusterReadPodMismatch(ctx, w, want)
	if err != nil {
		return err
	}
	if !want {
		if err := r.revokeClusterRead(ctx, w); err != nil {
			return err
		}
		if mismatch {
			return errClusterReadRecreate
		}
		return nil
	}
	if mismatch {
		return errClusterReadRecreate
	}
	policy, ok := r.Network.(network.ClusterReadPolicy)
	if !ok {
		return errors.New("the network provider cannot scope cluster read to one cell; remove this cell from clusterRead.cells")
	}
	if err := r.requireClusterReadGuard(ctx, c); err != nil {
		return err
	}
	ns := namespace(w)
	if err := r.upsertOwned(ctx, w, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: clusterReadAccount, Namespace: ns}, AutomountServiceAccountToken: boolp(false)}, func(cur client.Object) bool {
		sa := cur.(*corev1.ServiceAccount)
		return sa.AutomountServiceAccountToken != nil && !*sa.AutomountServiceAccountToken
	}, func(cur client.Object) {
		cur.(*corev1.ServiceAccount).AutomountServiceAccountToken = boolp(false)
	}); err != nil {
		return err
	}
	kubeconfig := clusterReadKubeconfig(c.Target.Server)
	if err := r.upsertOwned(ctx, w, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: clusterReadConfigMap, Namespace: ns}, Data: map[string]string{"kubeconfig": kubeconfig}}, func(cur client.Object) bool {
		d := cur.(*corev1.ConfigMap).Data
		return len(d) == 1 && d["kubeconfig"] == kubeconfig
	}, func(cur client.Object) {
		cur.(*corev1.ConfigMap).Data = map[string]string{"kubeconfig": kubeconfig}
	}); err != nil {
		return err
	}
	if c.MCPTokenSecret != "" {
		if err := r.copyClusterReadMCPToken(ctx, w, c.MCPTokenSecret); err != nil {
			return err
		}
	}
	if err := r.syncClusterReadPolicy(ctx, w, policy.ClusterReadObject(ns, string(w.UID), c.Target)); err != nil {
		return err
	}
	return r.ensureClusterReadBinding(ctx, w, c.ClusterRole)
}

var errClusterReadRecreate = errors.New("cluster read was turned on or off after this cell's worker was created; its access is now exactly what the installation lists, but the worker pod keeps the old shape: recreate the cell (docs/cluster-read.md)")

// clusterReadPodMismatch reports whether an existing Sandbox was created with
// the other setting. A missing Sandbox is not a mismatch.
func (r *Reconciler) clusterReadPodMismatch(ctx context.Context, w *api.ProjectWorkspace, want bool) (bool, error) {
	sb := &unstructured.Unstructured{}
	sb.SetGroupVersionKind(schema.GroupVersionKind{Group: "agents.x-k8s.io", Version: "v1beta1", Kind: "Sandbox"})
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "project"}, sb)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	account, _, _ := unstructured.NestedString(sb.Object, "spec", "podTemplate", "spec", "serviceAccountName")
	return (account == clusterReadAccount) != want, nil
}

// upsertOwned creates obj, or checks the existing one belongs to this project
// and brings it back to the wanted state. It never adopts.
func (r *Reconciler) upsertOwned(ctx context.Context, w *api.ProjectWorkspace, obj client.Object, same func(client.Object) bool, set func(client.Object)) error {
	obj.SetLabels(map[string]string{api.OwnerLabel: string(w.UID)})
	cur := obj.DeepCopyObject().(client.Object)
	err := r.Get(ctx, client.ObjectKeyFromObject(obj), cur)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, obj)
	}
	if err != nil {
		return err
	}
	if err := owner(w, cur); err != nil {
		return err
	}
	if same(cur) {
		return nil
	}
	set(cur)
	return r.Update(ctx, cur)
}

func (r *Reconciler) copyClusterReadMCPToken(ctx context.Context, w *api.ProjectWorkspace, source string) error {
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.Config.Namespace, Name: source}, src); err != nil {
		return fmt.Errorf("cluster read MCP token Secret %s: %w", source, err)
	}
	token := src.Data["token"]
	if len(token) == 0 {
		return fmt.Errorf("cluster read MCP token Secret %s has no token key", source)
	}
	return r.upsertOwned(ctx, w, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: clusterReadMCPSecret, Namespace: namespace(w)}, Data: map[string][]byte{"token": token}}, func(cur client.Object) bool {
		d := cur.(*corev1.Secret).Data
		return len(d) == 1 && string(d["token"]) == string(token)
	}, func(cur client.Object) {
		cur.(*corev1.Secret).Data = map[string][]byte{"token": token}
	})
}

func (r *Reconciler) syncClusterReadPolicy(ctx context.Context, w *api.ProjectWorkspace, want *unstructured.Unstructured) error {
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(ciliumPolicyGVK)
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: network.ClusterReadPolicyName}, current)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, want)
	}
	if err != nil {
		return err
	}
	if err := owner(w, current); err != nil {
		return err
	}
	if same(current.Object["spec"], want.Object["spec"]) && current.GetLabels()[network.ClusterReadPolicyLabel] == network.ClusterReadPolicyName {
		return nil
	}
	labels := current.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[network.ClusterReadPolicyLabel] = network.ClusterReadPolicyName
	current.SetLabels(labels)
	current.Object["spec"] = want.Object["spec"]
	return r.Update(ctx, current)
}

// ensureClusterReadBinding makes the ClusterRoleBinding bind exactly the
// cell's cluster-read ServiceAccount to the read-only role. A binding that
// points elsewhere or lists other subjects is deleted and recreated, never
// updated; one not labelled for this project is never adopted.
func (r *Reconciler) ensureClusterReadBinding(ctx context.Context, w *api.ProjectWorkspace, role string) error {
	name := clusterReadBindingName(w)
	wantRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}
	subjects := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: clusterReadAccount, Namespace: namespace(w)}}
	cur := &rbacv1.ClusterRoleBinding{}
	err := r.Get(ctx, client.ObjectKey{Name: name}, cur)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	case cur.Labels[api.OwnerLabel] != string(w.UID):
		return fmt.Errorf("ClusterRoleBinding %s is not owned by this project", name)
	case cur.RoleRef == wantRef && slices.Equal(cur.Subjects, subjects):
		return nil
	default:
		// A changed roleRef is immutable, and the controller may not edit a
		// binding (RBAC and the admission policy both forbid it): delete it
		// and create it again.
		if err := r.Delete(ctx, cur); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	if err := r.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{api.OwnerLabel: string(w.UID), clusterReadBindingTag: "true"}},
		RoleRef:    wantRef,
		Subjects:   subjects,
	}); err != nil {
		return err
	}
	return r.audit(ctx, w, "cluster-read-granted")
}

// revokeClusterRead removes everything the feature created for this cell and
// reports success only when the ClusterRoleBinding is verified gone. It is
// safe to call for a cell that never had the feature.
func (r *Reconciler) revokeClusterRead(ctx context.Context, w *api.ProjectWorkspace) error {
	name := clusterReadBindingName(w)
	cur := &rbacv1.ClusterRoleBinding{}
	err := r.Get(ctx, client.ObjectKey{Name: name}, cur)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	default:
		if err := owner(w, cur); err != nil {
			return err
		}
		if err := r.Delete(ctx, cur); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err := r.Get(ctx, client.ObjectKey{Name: name}, &rbacv1.ClusterRoleBinding{}); err == nil {
			return errors.New("waiting for the cluster read binding to be removed")
		} else if !apierrors.IsNotFound(err) {
			return err
		}
		if err := r.audit(ctx, w, "cluster-read-revoked"); err != nil {
			return err
		}
	}
	ns := namespace(w)
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(ciliumPolicyGVK)
	switch err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: network.ClusterReadPolicyName}, policy); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	default:
		if err := owner(w, policy); err != nil {
			return err
		}
		if err := r.Delete(ctx, policy); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: clusterReadMCPSecret, Namespace: ns}},
		// The ServiceAccount goes too: a token minted for it by hand would
		// otherwise revive if the cell is listed again, and a worker pod that
		// still mounts it or the kubeconfig must fail to restart.
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: clusterReadConfigMap, Namespace: ns}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: clusterReadAccount, Namespace: ns}},
	} {
		found := obj.DeepCopyObject().(client.Object)
		switch err := r.Get(ctx, client.ObjectKeyFromObject(obj), found); {
		case apierrors.IsNotFound(err):
		case err != nil:
			return err
		default:
			if err := owner(w, found); err != nil {
				return err
			}
			if err := r.Delete(ctx, found); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

// SweepClusterRead deletes every cluster read ClusterRoleBinding that no
// longer belongs to a listed, existing cell: bindings left by a workspace
// removed while the controller was down, or by a cell unlisted while its
// workspace is gone. It runs once at startup; the per-cell path covers the
// rest. Bindings it did not label are never touched.
func (r *Reconciler) SweepClusterRead(ctx context.Context) error {
	if r.Config.ClusterRead == nil {
		return nil
	}
	var list api.ProjectWorkspaceList
	if err := r.List(ctx, &list, client.InNamespace(r.Config.Namespace)); err != nil {
		return err
	}
	keep := map[string]bool{}
	for i := range list.Items {
		if w := &list.Items[i]; r.usesClusterRead(w) && w.DeletionTimestamp == nil {
			keep[string(w.UID)] = true
		}
	}
	var bindings rbacv1.ClusterRoleBindingList
	if err := r.List(ctx, &bindings, client.MatchingLabels{clusterReadBindingTag: "true"}); err != nil {
		return err
	}
	var errs []error
	for i := range bindings.Items {
		b := &bindings.Items[i]
		if keep[b.Labels[api.OwnerLabel]] {
			continue
		}
		if err := r.Delete(ctx, b); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ClusterReadSweeper is a manager Runnable that runs SweepClusterRead once
// when this replica becomes leader, then idles. A failed sweep stops the
// manager, so an orphaned grant is retried by the restart, never ignored.
type ClusterReadSweeper struct{ Reconciler *Reconciler }

// Start implements manager.Runnable.
func (s ClusterReadSweeper) Start(ctx context.Context) error {
	if err := s.Reconciler.SweepClusterRead(ctx); err != nil {
		return fmt.Errorf("cluster read startup sweep: %w", err)
	}
	<-ctx.Done()
	return nil
}
