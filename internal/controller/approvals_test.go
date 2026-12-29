package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/egressrules"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type fakeApprovals struct {
	approvals []store.Approval
	rules     []store.EgressRule
	err       error
}

func (f *fakeApprovals) ActiveApprovals(context.Context, string) ([]store.Approval, error) {
	return f.approvals, f.err
}

func (f *fakeApprovals) ActiveEgressRules(context.Context, string, time.Time) ([]store.EgressRule, error) {
	return f.rules, f.err
}

const digestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func exactApproval(id int64, host string) store.Approval {
	return store.Approval{ID: id, CreatedBy: "operator", CreatedAt: time.Unix(1000+id, 0), Target: store.Target{
		Scheme: "https", Host: host, Port: 443, Method: "POST", Path: "/v1/search",
		Fingerprint: store.ExactFingerprint(digestA, digestA, digestA),
	}}
}

func egressRule(t *testing.T, g egressrules.Grant) store.EgressRule {
	t.Helper()
	g.Actor, g.Created = "operator", 1000
	g, err := egressrules.Normalize(g)
	if err != nil {
		t.Fatal(err)
	}
	return store.EgressRule{ID: 1, Grant: g}
}

func gatewaySecret(t *testing.T, r *Reconciler, w *api.ProjectWorkspace) *corev1.Secret {
	t.Helper()
	s := &corev1.Secret{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: namespace(w), Name: "proxy-ca"}, s); err != nil {
		t.Fatal(err)
	}
	return s
}

func useProfile(t *testing.T, r *Reconciler, w *api.ProjectWorkspace, approve bool) {
	t.Helper()
	ctx := context.Background()
	p := &api.AccessProfile{}
	err := r.Get(ctx, types.NamespacedName{Name: "ask"}, p)
	if err != nil {
		p = &api.AccessProfile{ObjectMeta: metav1.ObjectMeta{Name: "ask"}, Spec: api.AccessProfileSpec{Level: api.AccessLevelAsk, ApproveRequests: approve}}
		if err = r.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	} else {
		p.Spec.ApproveRequests = approve
		if err = r.Update(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if w.Spec.AccessProfileName != "ask" {
		w.Spec.AccessProfileName = "ask"
		w.Generation++
		if err = r.Update(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
}

func networkSpec(t *testing.T, r *Reconciler, w *api.ProjectWorkspace) string {
	t.Helper()
	raw, _ := json.Marshal(proxyNetworkPolicy(t, r, w).Object["spec"])
	return string(raw)
}

// Ask mode end to end in the controller: switching the profile on restarts
// the proxy with approvals on and the document in its gateway Secret; an
// approval adds the name to the network policy and the document without a
// restart; a revocation removes both; switching off empties the document
// (never removes it) and takes the names out again.
func TestAskModeApprovalsReachProxyAndNetwork(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	db := &fakeApprovals{}
	r.Approvals = db
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, ok := gatewaySecret(t, r, w).Data[proxy.ApprovalsKey]; ok {
		t.Fatal("approvals key written with Ask mode off")
	}

	useProfile(t, r, w, true)
	pod := runningProxyPod(t, r, w)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal("switching Ask mode on", err)
	}
	if _, cfg := proxyPolicy(t, r, w); !cfg.Approvals {
		t.Fatal("proxy policy does not turn approvals on")
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(pod), pod); err == nil {
		t.Fatal("proxy not restarted to read approvals on")
	}
	raw, ok := gatewaySecret(t, r, w).Data[proxy.ApprovalsKey]
	if !ok {
		t.Fatal("approvals key missing: the proxy would not start ready")
	}
	doc, err := proxy.ParseApprovals(raw)
	if err != nil || doc.Revision != 1 || len(doc.Rules)+len(doc.Requests) != 0 {
		t.Fatalf("first document: %s %v", raw, err)
	}

	// Approvals: an exact request, an approved tunnel host, a wildcard rule,
	// and names no approval may reach.
	db.approvals = []store.Approval{
		exactApproval(1, "api.example.org"),
		{ID: 2, CreatedBy: "operator", CreatedAt: time.Unix(2000, 0), Target: store.Target{Scheme: "https", Host: "files.example.net", Port: 443, Method: proxy.RefusalConnect, Path: "/"}},
		exactApproval(3, "api.anthropic.com"),
	}
	db.rules = []store.EgressRule{
		egressRule(t, egressrules.Grant{Kind: egressrules.KindWildcard, Host: "*.cdn.example.io", Apex: true, Methods: []string{"GET"}}),
	}
	pod = runningProxyPod(t, r, w)
	if err = r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err = r.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		t.Fatal("proxy restarted for an approval; it reads the document live")
	}
	doc, _ = proxy.ParseApprovals(gatewaySecret(t, r, w).Data[proxy.ApprovalsKey])
	if doc.Revision != 2 || len(doc.Requests) != 2 || len(doc.Rules) != 2 {
		t.Fatalf("document: %+v", doc)
	}
	var host egressrules.Grant
	for _, g := range doc.Rules {
		if g.Host == "files.example.net" {
			host = g
		}
	}
	if host.Kind != egressrules.KindDomain || strings.Join(host.Methods, ",") != "GET,HEAD" {
		t.Fatalf("approved tunnel host is not a read-only domain rule: %+v", host)
	}
	net := networkSpec(t, r, w)
	for _, want := range []string{`{"matchName":"api.example.org"}`, `{"matchName":"files.example.net"}`, `{"matchPattern":"*.cdn.example.io"}`, `{"matchName":"cdn.example.io"}`} {
		if !strings.Contains(net, want) {
			t.Fatal("network policy does not admit", want, net)
		}
	}
	if strings.Contains(net, "api.anthropic.com") {
		t.Fatal("network policy lists a provider host through an approval")
	}

	// Unchanged: same revision.
	if err = r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if again, _ := proxy.ParseApprovals(gatewaySecret(t, r, w).Data[proxy.ApprovalsKey]); again.Revision != 2 {
		t.Fatal("revision moved without a change", again.Revision)
	}

	// The database is down: the document stays as it is.
	db.err = errors.New("down")
	if err = r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if again, _ := proxy.ParseApprovals(gatewaySecret(t, r, w).Data[proxy.ApprovalsKey]); again.Revision != 2 || len(again.Requests) != 2 {
		t.Fatal("document changed while the database was down", again)
	}
	db.err = nil

	// Revoked: out of the document and the network policy.
	db.approvals = db.approvals[1:]
	if err = r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if net = networkSpec(t, r, w); strings.Contains(net, "api.example.org") {
		t.Fatal("revoked name still in the network policy")
	}

	// Drift: a network policy that matches neither document is refused.
	np := proxyNetworkPolicy(t, r, w)
	np.Object["spec"] = map[string]any{"endpointSelector": map[string]any{}}
	if err = r.Update(ctx, np); err != nil {
		t.Fatal(err)
	}
	db.approvals = append(db.approvals, exactApproval(4, "new.example.org"))
	if err = r.ensure(ctx, w); err == nil || !strings.Contains(err.Error(), "drift") {
		t.Fatal("drifted network policy accepted", err)
	}
	if raw := gatewaySecret(t, r, w).Data[proxy.ApprovalsKey]; strings.Contains(string(raw), "new.example.org") {
		t.Fatal("document written despite drift", string(raw))
	}
}

// Switching Ask mode off empties the document (a proxy that saw the key
// treats its removal as tampering) and takes the approved names out of the
// network policy.
func TestAskModeOffEmptiesDocument(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	db := &fakeApprovals{approvals: []store.Approval{exactApproval(1, "api.example.org")}}
	r.Approvals = db
	useProfile(t, r, w, true)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(networkSpec(t, r, w), "api.example.org") {
		t.Fatal("approved name not admitted")
	}
	useProfile(t, r, w, false)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal("switching Ask mode off", err)
	}
	raw, ok := gatewaySecret(t, r, w).Data[proxy.ApprovalsKey]
	doc, err := proxy.ParseApprovals(raw)
	if !ok || err != nil || len(doc.Requests)+len(doc.Rules) != 0 || doc.Revision != 2 {
		t.Fatalf("document after switching off: %q %v", raw, err)
	}
	if _, cfg := proxyPolicy(t, r, w); cfg.Approvals {
		t.Fatal("approvals still on")
	}
	if strings.Contains(networkSpec(t, r, w), "api.example.org") {
		t.Fatal("approved name still admitted with Ask mode off")
	}
}

// Without a database Ask mode stays off whatever the profile says.
func TestAskModeNeedsDatabase(t *testing.T) {
	ctx := context.Background()
	r, w, _ := fixture(t)
	useProfile(t, r, w, true)
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, cfg := proxyPolicy(t, r, w); cfg.Approvals {
		t.Fatal("approvals on without a database")
	}
	if _, ok := gatewaySecret(t, r, w).Data[proxy.ApprovalsKey]; ok {
		t.Fatal("approvals key written without a database")
	}
}

func TestApprovalsDocumentBounds(t *testing.T) {
	var many []store.Approval
	for i := range proxy.MaxExactApprovals + 10 {
		many = append(many, exactApproval(int64(i+1), "api.example.org"))
		many[i].Target.Path = "/v1/" + strings.Repeat("p", i%7) + string(rune('a'+i%26))
	}
	doc, raw, err := approvalsDocument(nil, many, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Requests) != proxy.MaxExactApprovals || doc.Requests[0].Created != many[len(many)-1].CreatedAt.Unix() {
		t.Fatalf("kept %d, newest first? %d", len(doc.Requests), doc.Requests[0].Created)
	}
	if _, err = proxy.ParseApprovals(raw); err != nil {
		t.Fatal(err)
	}
	bad := exactApproval(1, "api.example.org")
	bad.Target.Fingerprint = "v1:x:y:z"
	plain := exactApproval(2, "api.example.org")
	plain.Target.Scheme = "http"
	if doc, _, _ = approvalsDocument(nil, []store.Approval{bad, plain}, nil); len(doc.Requests) != 0 {
		t.Fatal("unusable approvals kept", doc.Requests)
	}
}

// Requests filed without digests: an approved GET or HEAD admits reads of
// that one path (never a pattern); any other method admits nothing.
func TestApprovalsWithoutDigests(t *testing.T) {
	at := func(id int64, method, path string) store.Approval {
		return store.Approval{ID: id, CreatedBy: "operator", CreatedAt: time.Unix(1000, 0), Target: store.Target{Scheme: "https", Host: "registry.example.org", Port: 443, Method: method, Path: path}}
	}
	doc, _, err := approvalsDocument(nil, []store.Approval{
		at(1, "GET", "/left-pad/-/left-pad-1.3.0.tgz"),
		at(2, "POST", "/upload"),
		at(3, "GET", "/files/**"),
		at(4, "GET", "/a%2Fb"),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Requests) != 0 || len(doc.Rules) != 1 {
		t.Fatalf("document: %+v", doc)
	}
	g := doc.Rules[0]
	if g.Kind != egressrules.KindPath || g.Path != "/left-pad/-/left-pad-1.3.0.tgz" || strings.Join(g.Methods, ",") != "GET,HEAD" {
		t.Fatalf("rule: %+v", g)
	}
}
