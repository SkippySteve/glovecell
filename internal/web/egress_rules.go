package web

// Broad web rules for Ask mode (docs/proxy-approvals.md): an approver adds a
// path pattern on one host, a whole host or a wildcard domain for a project
// in Ask mode, for a day, a week, a month or until removed. The rules live in
// the database (egress_rules table); the controller writes them into the
// project proxy's approvals document and lists the names in its network
// policy (internal/controller/approvals.go). Nothing here reaches the proxy
// directly.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/egressrules"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/store"
)

// ruleLifetimes are the expiry choices the console offers; 0 keeps the rule
// until it is removed.
var ruleLifetimes = map[string]time.Duration{"1d": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour, "permanent": 0}

// askPolicy returns the project's running proxy policy when it is in Ask
// mode. Rules are checked against it: the hosts no approval may reach
// depend on it (private hosts, the platform floor, the reader).
func (s *Server) askPolicy(ctx context.Context, obj *api.ProjectWorkspace) (proxy.Config, int, string) {
	var cfg proxy.Config
	if !s.askMode() {
		return cfg, http.StatusConflict, "Ask mode is switched off for this deployment (EGRESS_APPROVALS_ENABLED)"
	}
	ns := obj.Status.Namespace
	if !projectNamespacePattern.MatchString(ns) {
		return cfg, http.StatusConflict, "the project has no sandbox yet"
	}
	cm := &corev1.ConfigMap{}
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: "proxy-policy"}, cm); err != nil || cm.Labels[api.OwnerLabel] != string(obj.UID) {
		return cfg, http.StatusConflict, "the project's proxy policy is not ready yet"
	}
	if json.Unmarshal([]byte(cm.Data["policy.json"]), &cfg) != nil {
		return cfg, http.StatusConflict, "the project's proxy policy is unreadable"
	}
	if !cfg.Approvals {
		return cfg, http.StatusConflict, "this project is not in Ask mode; broad rules apply only there"
	}
	return cfg, 0, ""
}

// listEgressRules serves GET /api/v1/workspaces/{name}/egress-rules
// (?include=revoked&before=<id>&limit=).
func (s *Server) listEgressRules(w http.ResponseWriter, r *http.Request) {
	obj, ok := s.databaseWorkspace(w, r)
	if !ok {
		return
	}
	limit, okLimit := queryLimit(r)
	before, okBefore := queryBefore(r)
	include := r.URL.Query().Get("include")
	if !okLimit || !okBefore || include != "" && include != "revoked" {
		http.Error(w, "invalid filter", http.StatusBadRequest)
		return
	}
	items, err := s.Database.Store.EgressRules(r.Context(), string(obj.UID), store.EgressRuleFilter{IncludeRevoked: include == "revoked", BeforeID: before, Limit: limit})
	if err != nil {
		storeError(w, err)
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, rule := range items {
		out = append(out, map[string]any{"rule": rule, "text": egressrules.Describe(rule.Grant)})
	}
	writeJSON(w, map[string]any{"rules": out})
}

// ruleBody is a broad rule as the console submits it.
type ruleBody struct {
	Kind      string   `json:"kind"`
	Host      string   `json:"host"`
	Path      string   `json:"path,omitempty"`
	Methods   []string `json:"methods,omitempty"`
	AnyMethod bool     `json:"anyMethod,omitempty"`
	Apex      bool     `json:"apex,omitempty"`
	// Expires is 1d, 7d, 30d or permanent.
	Expires string `json:"expires"`
	Reason  string `json:"reason,omitempty"`
}

// addEgressRule serves POST /api/v1/workspaces/{name}/egress-rules. Only an
// approver may add a rule; it is recorded with the approver and their group.
// A rule over a host no approval may reach is refused here, and the proxy
// and network policy would refuse it too.
func (s *Server) addEgressRule(w http.ResponseWriter, r *http.Request) {
	obj, ok := s.databaseWorkspace(w, r)
	if !ok {
		return
	}
	actor, group, ok := s.requireApprover(w, r)
	if !ok {
		return
	}
	var body ruleBody
	if e := decode(w, r, &body); e != nil {
		http.Error(w, "invalid rule", http.StatusBadRequest)
		return
	}
	lifetime, ok := ruleLifetimes[body.Expires]
	if !ok {
		http.Error(w, "expires must be 1d, 7d, 30d or permanent", http.StatusBadRequest)
		return
	}
	if !obj.DeletionTimestamp.IsZero() || obj.Spec.DesiredState == api.DesiredRemoved {
		http.Error(w, "project is being removed", http.StatusConflict)
		return
	}
	cfg, status, msg := s.askPolicy(r.Context(), obj)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}
	g := egressrules.Grant{Kind: body.Kind, Host: body.Host, Path: body.Path, Methods: body.Methods, AnyMethod: body.AnyMethod, Apex: body.Apex, Actor: actor, Created: time.Now().Unix()}
	switch g.Kind {
	case egressrules.KindPath, egressrules.KindDomain, egressrules.KindWildcard:
	default:
		http.Error(w, "kind must be path, domain or wildcard", http.StatusBadRequest)
		return
	}
	g, err := egressrules.Normalize(g)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if base, wildcard := strings.CutPrefix(g.Host, "*."); wildcard && !proxy.WildcardApprovalAllowed(cfg, base) || !wildcard && !proxy.ApprovalHostAllowed(cfg, g.Host) {
		http.Error(w, g.Host+" covers a host whose access the project manages separately (model providers, GitHub, private or denied hosts); it cannot be approved here", http.StatusBadRequest)
		return
	}
	var expires *time.Time
	if lifetime > 0 {
		t := time.Now().Add(lifetime).UTC()
		expires = &t
	}
	ctx, span := otel.Tracer("agent-project-controller").Start(r.Context(), "access.rule.add", trace.WithAttributes(
		attribute.String("workspace_uid", string(obj.UID)), attribute.String("kind", g.Kind), attribute.String("host", g.Host)))
	defer span.End()
	rule, err := s.Database.Store.AddEgressRule(ctx, store.NewEgressRule{WorkspaceUID: string(obj.UID), Workspace: obj.Name, Grant: g, ExpiresAt: expires, Actor: actor, Group: group, Reason: body.Reason})
	outcome := "recorded"
	if err != nil {
		outcome = "refused"
	}
	decisions.Add(ctx, 1, metric.WithAttributes(attribute.String("type", "rule"), attribute.String("status", outcome)))
	if err != nil {
		storeError(w, err)
		return
	}
	slog.InfoContext(ctx, "web rule added", "workspace", obj.Name, "workspace_uid", string(obj.UID), "rule", rule.ID, "kind", g.Kind, "host", g.Host, "actor", actor, "approver_group", group, "expires", body.Expires)
	s.Database.changed(obj.Name)
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, map[string]any{"rule": rule, "text": egressrules.Describe(rule.Grant)})
}

// revokeEgressRule serves DELETE /api/v1/workspaces/{name}/egress-rules/{id},
// with an optional {"reason": ""} body. Approvers only; recorded.
func (s *Server) revokeEgressRule(w http.ResponseWriter, r *http.Request) {
	obj, ok := s.databaseWorkspace(w, r)
	if !ok {
		return
	}
	actor, group, ok := s.requireApprover(w, r)
	if !ok {
		return
	}
	id, ok := pathID(r, "id")
	var body struct {
		Reason string `json:"reason,omitempty"`
	}
	if e := decode(w, r, &body); e != nil && !errors.Is(e, io.EOF) || !ok {
		http.Error(w, "invalid revocation", http.StatusBadRequest)
		return
	}
	ctx, span := otel.Tracer("agent-project-controller").Start(r.Context(), "access.rule.revoke", trace.WithAttributes(
		attribute.String("workspace_uid", string(obj.UID)), attribute.Int64("rule_id", id)))
	defer span.End()
	rule, err := s.Database.Store.RevokeEgressRule(ctx, store.EgressRuleRevocation{WorkspaceUID: string(obj.UID), RuleID: id, Actor: actor, Group: group, Reason: body.Reason})
	outcome := "recorded"
	if err != nil {
		outcome = "refused"
	}
	decisions.Add(ctx, 1, metric.WithAttributes(attribute.String("type", "rule-revoke"), attribute.String("status", outcome)))
	if err != nil {
		storeError(w, err)
		return
	}
	slog.InfoContext(ctx, "web rule revoked", "workspace", obj.Name, "workspace_uid", string(obj.UID), "rule", id, "actor", actor, "approver_group", group, "host", rule.Grant.Host)
	s.Database.changed(obj.Name)
	writeJSON(w, map[string]any{"rule": rule})
}
