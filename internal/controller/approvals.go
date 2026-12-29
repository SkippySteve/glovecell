package controller

// Ask mode (docs/access-levels.md, docs/proxy-approvals.md): a cell whose
// access profile sets approveRequests gets the approvals document in its
// proxy's gateway Secret. The document is built from the database: the
// exact approvals a person granted on refused requests, and the broad web
// rules added in the console. syncApprovals keeps the document and the
// network policy in step on every reconcile:
//
//  1. the network policy moves to the union of the names the running
//     document needs and the names the new one needs,
//  2. the document is written (the proxy reads it on every request),
//  3. the network policy moves to the names the new document needs.
//
// A name added is admitted by the network first and by the proxy once the
// document arrives; a name removed is refused by the proxy once the document
// arrives and by the network at once. Either way each layer only narrows the
// other while they differ.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/egressrules"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/store"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// ApprovalSource is the part of the database Ask mode reads.
type ApprovalSource interface {
	ActiveApprovals(ctx context.Context, workspaceUID string) ([]store.Approval, error)
	ActiveEgressRules(ctx context.Context, workspaceUID string, now time.Time) ([]store.EgressRule, error)
}

// ApprovalNotifier wakes the controller for a cell when its approvals
// change, so a decision reaches the proxy without waiting for the periodic
// reconcile.
type ApprovalNotifier struct {
	namespace string
	events    chan event.GenericEvent
}

// NewApprovalNotifier returns a notifier for the cells in namespace.
func NewApprovalNotifier(namespace string) *ApprovalNotifier {
	return &ApprovalNotifier{namespace: namespace, events: make(chan event.GenericEvent, 64)}
}

// Changed asks for a reconcile of the named cell. It never blocks: when the
// queue is full the periodic reconcile catches up.
func (n *ApprovalNotifier) Changed(cell string) {
	if n == nil || cell == "" {
		return
	}
	w := &api.ProjectWorkspace{}
	w.Namespace, w.Name = n.namespace, cell
	select {
	case n.events <- event.GenericEvent{Object: w}:
	default:
	}
}

// approvalState is what syncApprovals settled for one reconcile.
type approvalState struct {
	// raw is the egress-approvals key of the proxy's gateway Secret; nil
	// leaves the key out.
	raw []byte
	// doc is the parsed document while Ask mode is on, else nil.
	doc *proxy.Approvals
}

// approvalsOn reports whether the cell's proxy runs in Ask mode: its profile
// asks for approvals and the deployment has a database to keep them.
func (r *Reconciler) approvalsOn(p *api.AccessProfile) bool {
	return p != nil && p.Spec.ApproveRequests && r.Approvals != nil
}

// networkHosts lists the names the network policy admits for cfg: the policy
// hosts, then the names the approvals need (Ask mode only), each once.
func networkHosts(cfg proxy.Config, approved *approvalState) []string {
	hosts := policyHosts(cfg)
	if !cfg.Approvals || approved == nil || approved.doc == nil {
		return hosts
	}
	for _, host := range proxy.ApprovalNetworkHosts(cfg, approved.doc) {
		if !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// approvalsDocument builds the document for the active approvals and rules.
// Rules come first. An approved tunnel refusal (a host, before inspection)
// becomes a domain rule for GET and HEAD only: anything else to that host is
// refused and filed again, one exact request at a time. An approved GET or
// HEAD filed without digests becomes a GET/HEAD rule for exactly that path;
// other requests without digests admit nothing. Exact approvals keep the
// newest MaxExactApprovals. Entries the proxy would reject are skipped.
// The revision moves on only when the content changes.
func approvalsDocument(prev *proxy.Approvals, approvals []store.Approval, rules []store.EgressRule) (*proxy.Approvals, []byte, error) {
	doc := &proxy.Approvals{Rules: []egressrules.Grant{}, Requests: []proxy.ExactApproval{}}
	for _, rule := range rules {
		g := rule.Grant
		g.Expires = 0
		if rule.ExpiresAt != nil {
			g.Expires = rule.ExpiresAt.Unix()
		}
		if g.Passthrough || (g.Kind != egressrules.KindPath && g.Kind != egressrules.KindDomain && g.Kind != egressrules.KindWildcard) || egressrules.Validate(g) != nil {
			continue
		}
		if len(doc.Rules) < egressrules.MaxGrants {
			doc.Rules = append(doc.Rules, g)
		}
	}
	newest := slices.Clone(approvals)
	slices.SortFunc(newest, func(a, b store.Approval) int { return cmp.Compare(b.ID, a.ID) })
	for _, a := range newest {
		t := a.Target
		if t.Scheme != "https" || t.Port != 443 {
			continue
		}
		if t.Method == proxy.RefusalConnect {
			g, err := egressrules.Normalize(egressrules.Grant{Kind: egressrules.KindDomain, Host: t.Host, Methods: []string{"GET", "HEAD"}, Actor: a.CreatedBy, Created: a.CreatedAt.Unix()})
			if err == nil && len(doc.Rules) < egressrules.MaxGrants && !slices.ContainsFunc(doc.Rules, func(have egressrules.Grant) bool { return have.ID == g.ID }) {
				doc.Rules = append(doc.Rules, g)
			}
			continue
		}
		if t.Fingerprint == "" {
			// Filed without digests (through the access-request API): a
			// read-only rule for that one path, never a pattern.
			if (t.Method == "GET" || t.Method == "HEAD") && !strings.Contains(t.Path, "*") {
				g, err := egressrules.Normalize(egressrules.Grant{Kind: egressrules.KindPath, Host: t.Host, Path: t.Path, Methods: []string{"GET", "HEAD"}, Actor: a.CreatedBy, Created: a.CreatedAt.Unix()})
				if err == nil && g.Path == t.Path && len(doc.Rules) < egressrules.MaxGrants && !slices.ContainsFunc(doc.Rules, func(have egressrules.Grant) bool { return have.ID == g.ID }) {
					doc.Rules = append(doc.Rules, g)
				}
			}
			continue
		}
		q, b, h, ok := store.ParseExactFingerprint(t.Fingerprint)
		if !ok || len(doc.Requests) >= proxy.MaxExactApprovals {
			continue
		}
		e := proxy.NewExactApproval(t.Host, t.Method, t.Path, q, b, h)
		e.Actor, e.Created = a.CreatedBy, a.CreatedAt.Unix()
		if e.Validate() == nil {
			doc.Requests = append(doc.Requests, e)
		}
	}
	if prev != nil {
		doc.Revision = prev.Revision
		before, _ := json.Marshal(prev.Rules)
		after, _ := json.Marshal(doc.Rules)
		beforeReq, _ := json.Marshal(prev.Requests)
		afterReq, _ := json.Marshal(doc.Requests)
		if string(before) != string(after) || string(beforeReq) != string(afterReq) {
			doc.Revision++
		}
	} else {
		doc.Revision = 1
	}
	for {
		raw, err := json.Marshal(doc)
		if err != nil {
			return nil, nil, err
		}
		if len(raw) <= proxy.MaxApprovalsBytes {
			if _, err = proxy.ParseApprovals(raw); err != nil {
				return nil, nil, err
			}
			return doc, raw, nil
		}
		if len(doc.Requests) == 0 {
			return nil, nil, errors.New("approvals document too large")
		}
		doc.Requests = doc.Requests[:len(doc.Requests)-1] // the oldest goes first
	}
}

// sameApprovals compares two documents without their revisions.
func sameApprovals(a, b *proxy.Approvals) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := *a, *b
	x.Revision, y.Revision = 0, 0
	rawX, _ := json.Marshal(x)
	rawY, _ := json.Marshal(y)
	return string(rawX) == string(rawY)
}

// syncApprovals brings the cell's approvals document and network policy in
// step with the database, and returns the state objects() and the other
// policy steps build on. With Ask mode off the key is left out, or emptied
// when an earlier proxy saw it (the proxy treats a vanished key as
// tampering). If the database cannot be read, the current document stays.
func (r *Reconciler) syncApprovals(ctx context.Context, w *api.ProjectWorkspace) (*approvalState, error) {
	profile, err := r.accessProfile(ctx, w)
	if err != nil {
		return nil, err
	}
	on := r.approvalsOn(profile)
	ns := namespace(w)
	secret := &corev1.Secret{}
	secretErr := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy-ca"}, secret)
	if secretErr != nil && !apierrors.IsNotFound(secretErr) {
		return nil, secretErr
	}
	var current *proxy.Approvals
	currentRaw, present := []byte(nil), false
	if secretErr == nil {
		if err = owner(w, secret); err != nil {
			return nil, err
		}
		currentRaw, present = secret.Data[proxy.ApprovalsKey]
		if present {
			if current, err = proxy.ParseApprovals(currentRaw); err != nil {
				return nil, errors.New("approvals document drift detected")
			}
		}
	}
	if !on && !present {
		return &approvalState{}, nil
	}
	want := &approvalState{}
	if on {
		want.doc, want.raw, err = r.approvalsFromStore(ctx, w, current, currentRaw)
	} else {
		// Emptied, not removed: an empty document approves nothing.
		_, want.raw, err = approvalsDocument(current, nil, nil)
	}
	if err != nil {
		return nil, err
	}
	if secretErr != nil {
		return want, nil // objects() creates the Secret with the document
	}
	cm := &corev1.ConfigMap{}
	if err = r.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy-policy"}, cm); err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	var cfg proxy.Config
	cfgKnown := err == nil
	if cfgKnown {
		if err = owner(w, cm); err != nil {
			return nil, err
		}
		if len(cm.Data) != 1 || json.Unmarshal([]byte(cm.Data["policy.json"]), &cfg) != nil {
			return nil, errors.New("proxy policy drift detected")
		}
	}
	var oldObjects, unionObjects, newObjects []*unstructured.Unstructured
	if cfgKnown && cfg.Approvals {
		running := &approvalState{doc: current}
		oldHosts := networkHosts(cfg, running)
		newHosts := networkHosts(cfg, want)
		if !slices.Equal(oldHosts, newHosts) {
			union := slices.Clone(oldHosts)
			for _, host := range newHosts {
				if !slices.Contains(union, host) {
					union = append(union, host)
				}
			}
			plain := proxy.PlainHosts(cfg.Rules)
			oldObjects = r.Network.Objects(ns, string(w.UID), oldHosts, plain)
			unionObjects = r.Network.Objects(ns, string(w.UID), union, plain)
			newObjects = r.Network.Objects(ns, string(w.UID), newHosts, plain)
		}
	}
	if newObjects != nil {
		if err = r.moveNetwork(ctx, w, [][]*unstructured.Unstructured{oldObjects, unionObjects, newObjects}, unionObjects); err != nil {
			return nil, err
		}
	}
	if !present || string(currentRaw) != string(want.raw) {
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		secret.Data[proxy.ApprovalsKey] = want.raw
		if err = r.Update(ctx, secret); err != nil {
			return nil, err
		}
	}
	if newObjects != nil {
		if err = r.moveNetwork(ctx, w, [][]*unstructured.Unstructured{unionObjects, newObjects}, newObjects); err != nil {
			return nil, err
		}
	}
	return want, nil
}

// approvalsFromStore builds the document from the database. If the database
// cannot be read, the current document stays (an empty one if there is none):
// nothing new is approved until it is back.
func (r *Reconciler) approvalsFromStore(ctx context.Context, w *api.ProjectWorkspace, current *proxy.Approvals, currentRaw []byte) (*proxy.Approvals, []byte, error) {
	approvals, err := r.Approvals.ActiveApprovals(ctx, string(w.UID))
	var rules []store.EgressRule
	if err == nil {
		rules, err = r.Approvals.ActiveEgressRules(ctx, string(w.UID), time.Now())
	}
	if err != nil {
		slog.WarnContext(ctx, "approvals unavailable; the proxy keeps its current approvals", "workspace_uid", string(w.UID), "error", err)
		if current == nil {
			return approvalsDocument(nil, nil, nil)
		}
		return current, currentRaw, nil
	}
	doc, raw, err := approvalsDocument(current, approvals, rules)
	if err != nil {
		return nil, nil, err
	}
	if sameApprovals(current, doc) {
		return current, currentRaw, nil
	}
	return doc, raw, nil
}

// moveNetwork sets each of the cell's network policies to want after
// checking that every one matches one of the accepted sets; anything else is
// drift and changes nothing. A policy not created yet is left to objects().
func (r *Reconciler) moveNetwork(ctx context.Context, w *api.ProjectWorkspace, accepted [][]*unstructured.Unstructured, want []*unstructured.Unstructured) error {
	for _, set := range accepted {
		if len(set) != len(want) {
			return errors.New("network provider changed during approvals update")
		}
	}
	live := make([]*unstructured.Unstructured, len(want))
	for i, next := range want {
		got := next.DeepCopy()
		if err := r.Get(ctx, client.ObjectKeyFromObject(next), got); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}
		if err := owner(w, got); err != nil {
			return err
		}
		known := false
		for _, set := range accepted {
			if set[i].GetName() != next.GetName() || set[i].GroupVersionKind() != next.GroupVersionKind() {
				return errors.New("network provider changed during approvals update")
			}
			known = known || same(got.Object["spec"], set[i].Object["spec"])
		}
		if !known {
			return errors.New("network policy drift detected during approvals update")
		}
		live[i] = got
	}
	for i, got := range live {
		if got == nil || same(got.Object["spec"], want[i].Object["spec"]) {
			continue
		}
		got.Object["spec"] = want[i].Object["spec"]
		if err := r.Update(ctx, got); err != nil {
			return err
		}
	}
	return nil
}
