package store

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/egressrules"
)

// History actions written by the store itself, in the same transaction as
// the change they describe.
const (
	ActionRequestCreated  = "access-requested"
	ActionRequestApproved = "request-approved"
	ActionRequestDenied   = "request-denied"
	ActionApprovalRevoked = "approval-revoked"
	ActionRuleAdded       = "egress-rule-added"
	ActionRuleRevoked     = "egress-rule-revoked"
)

const exactFingerprintPrefix = "v1:"

var digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ExactFingerprint is the Fingerprint of an exact request: the lower-case
// SHA-256 hex digests of its query form, body and forwarded headers, as the
// cell proxy computes them for an exact approval.
func ExactFingerprint(query, body, headers string) string {
	return exactFingerprintPrefix + query + ":" + body + ":" + headers
}

// ParseExactFingerprint splits an ExactFingerprint; ok is false for anything
// else (older records, a request filed by hand).
func ParseExactFingerprint(f string) (query, body, headers string, ok bool) {
	rest, found := strings.CutPrefix(f, exactFingerprintPrefix)
	parts := strings.Split(rest, ":")
	if !found || len(parts) != 3 {
		return "", "", "", false
	}
	for _, p := range parts {
		if !digestRE.MatchString(p) {
			return "", "", "", false
		}
	}
	return parts[0], parts[1], parts[2], true
}

// normalizeRule checks a rule for the approvals document: path, domain or
// wildcard, no pass-through, no Git source, an expiry in the future.
func normalizeRule(n NewEgressRule, now time.Time) (egressrules.Grant, error) {
	if n.WorkspaceUID == "" || n.Actor == "" || len(n.Reason) > 1024 {
		return egressrules.Grant{}, fmt.Errorf("%w: rule needs a workspace and actor; reason at most 1024 bytes", ErrInvalid)
	}
	g := n.Grant
	g.Expires, g.Source, g.Actor, g.Created = 0, "", n.Actor, now.Unix()
	if n.ExpiresAt != nil {
		if !n.ExpiresAt.After(now) {
			return g, fmt.Errorf("%w: expiry must be in the future", ErrInvalid)
		}
		g.Expires = n.ExpiresAt.Unix()
	}
	switch g.Kind {
	case egressrules.KindPath, egressrules.KindDomain, egressrules.KindWildcard:
	default:
		return g, fmt.Errorf("%w: only path, domain and wildcard rules", ErrInvalid)
	}
	if g.Passthrough {
		return g, fmt.Errorf("%w: pass-through is not supported", ErrInvalid)
	}
	g, err := egressrules.Normalize(g)
	if err != nil {
		return g, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return g, nil
}

func ruleDetails(r EgressRule) map[string]string {
	d := map[string]string{"rule": strconv.FormatInt(r.ID, 10), "kind": r.Grant.Kind, "host": r.Grant.Host, "scope": r.Grant.ID}
	if r.Grant.Path != "" {
		d["path"] = r.Grant.Path
	}
	if r.Grant.AnyMethod {
		d["methods"] = "any"
	} else {
		d["methods"] = strings.Join(r.Grant.Methods, ",")
	}
	if r.Grant.Apex {
		d["apex"] = "true"
	}
	if r.ExpiresAt != nil {
		d["expires"] = r.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return d
}

// RuleText renders a rule for messages.
func RuleText(g egressrules.Grant) string {
	methods := "any method"
	if !g.AnyMethod {
		methods = strings.Join(g.Methods, ",")
	}
	switch g.Kind {
	case egressrules.KindPath:
		return methods + " https://" + g.Host + g.Path
	case egressrules.KindWildcard:
		if g.Apex {
			return methods + " " + g.Host + " and " + strings.TrimPrefix(g.Host, "*.")
		}
	}
	return methods + " " + g.Host
}

func ruleAddedEvent(r EgressRule, n NewEgressRule, replaced bool) Event {
	d := ruleDetails(r)
	if n.Group != "" {
		d["approverGroup"] = n.Group
	}
	if n.Reason != "" {
		d["reason"] = n.Reason
	}
	verb := "Added"
	key := fmt.Sprintf("egress-rule-%d-added", r.ID)
	if replaced {
		verb = "Renewed"
		key = fmt.Sprintf("egress-rule-%d-renewed-%d", r.ID, time.Now().UnixNano())
	}
	return Event{
		Key: key, WorkspaceUID: r.WorkspaceUID, Workspace: r.Workspace,
		Action: ActionRuleAdded, Actor: n.Actor, Source: "console", Time: time.Now().UTC(), Details: d,
		Message: fmt.Sprintf("%s web rule %d: %s by %s", verb, r.ID, RuleText(r.Grant), n.Actor),
	}
}

func ruleRevokedEvent(r EgressRule, v EgressRuleRevocation) Event {
	d := ruleDetails(r)
	if v.Group != "" {
		d["approverGroup"] = v.Group
	}
	if v.Reason != "" {
		d["reason"] = v.Reason
	}
	at := time.Now().UTC()
	if r.RevokedAt != nil {
		at = *r.RevokedAt
	}
	return Event{
		Key: fmt.Sprintf("egress-rule-%d-revoked", r.ID), WorkspaceUID: r.WorkspaceUID, Workspace: r.Workspace,
		Action: ActionRuleRevoked, Actor: v.Actor, Source: "console", Time: at, Details: d,
		Message: fmt.Sprintf("Revoked web rule %d: %s by %s", r.ID, RuleText(r.Grant), v.Actor),
	}
}

func validateNewRequest(n NewRequest) error {
	if n.WorkspaceUID == "" || n.RequestedBy == "" || len(n.Reason) > 1024 {
		return fmt.Errorf("%w: request needs a workspace and requester; reason at most 1024 bytes", ErrInvalid)
	}
	if err := n.Target.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}

func validateDecision(d Decision) error {
	if d.WorkspaceUID == "" || d.RequestID <= 0 || d.Actor == "" || len(d.Reason) > 1024 {
		return fmt.Errorf("%w: decision needs a workspace, request and approver; reason at most 1024 bytes", ErrInvalid)
	}
	return nil
}

func validateSummary(x ProxySummary) error {
	if x.WorkspaceUID == "" || x.RequestID == "" || len(x.RequestID) > 128 || x.Time.IsZero() || (x.Decision != ProxyAllow && x.Decision != ProxyDeny) {
		return fmt.Errorf("%w: summary needs workspace, request ID, time and allow or deny", ErrInvalid)
	}
	if err := x.Target.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}

// URL renders a Target for messages.
func (t Target) URL() string {
	port := ""
	if !(t.Scheme == "https" && t.Port == 443) && !(t.Scheme == "http" && t.Port == 80) {
		port = ":" + strconv.Itoa(t.Port)
	}
	return t.Scheme + "://" + t.Host + port + t.Path
}

func targetDetails(t Target) map[string]string {
	d := map[string]string{"scheme": t.Scheme, "host": t.Host, "port": strconv.Itoa(t.Port), "method": t.Method, "path": t.Path}
	if t.Fingerprint != "" {
		d["fingerprint"] = t.Fingerprint
	}
	if p := t.Package; p != nil {
		d["package"] = p.Ecosystem + "/" + p.Name + "@" + p.Version
	}
	return d
}

func requestEvent(r AccessRequest) Event {
	d := targetDetails(r.Target)
	d["request"] = strconv.FormatInt(r.ID, 10)
	if r.Reason != "" {
		d["reason"] = r.Reason
	}
	return Event{
		Key: fmt.Sprintf("request-%d-created", r.ID), WorkspaceUID: r.WorkspaceUID, Workspace: r.Workspace,
		Action: ActionRequestCreated, Actor: r.RequestedBy, Source: "console", Time: r.CreatedAt, Details: d,
		Message: fmt.Sprintf("Access requested by %s: %s %s (request %d)", r.RequestedBy, r.Target.Method, r.Target.URL(), r.ID),
	}
}

func decisionEvent(r AccessRequest, a *Approval, d Decision) Event {
	details := targetDetails(r.Target)
	details["request"] = strconv.FormatInt(r.ID, 10)
	if d.Group != "" {
		details["approverGroup"] = d.Group
	}
	if d.Reason != "" {
		details["reason"] = d.Reason
	}
	action, verb := ActionRequestDenied, "denied"
	if d.Approve {
		action, verb = ActionRequestApproved, "approved"
		details["approval"] = strconv.FormatInt(a.ID, 10)
	}
	at := time.Now().UTC()
	if r.DecidedAt != nil {
		at = *r.DecidedAt
	}
	return Event{
		Key: fmt.Sprintf("request-%d-%s", r.ID, verb), WorkspaceUID: r.WorkspaceUID, Workspace: r.Workspace,
		Action: action, Actor: d.Actor, Source: "console", Time: at, Details: details,
		Message: fmt.Sprintf("%s %s %s (request %d) by %s", verbTitle(verb), r.Target.Method, r.Target.URL(), r.ID, d.Actor),
	}
}

func revocationEvent(a Approval, r Revocation) Event {
	details := targetDetails(a.Target)
	details["approval"] = strconv.FormatInt(a.ID, 10)
	if r.Group != "" {
		details["approverGroup"] = r.Group
	}
	if r.Reason != "" {
		details["reason"] = r.Reason
	}
	at := time.Now().UTC()
	if a.RevokedAt != nil {
		at = *a.RevokedAt
	}
	return Event{
		Key: fmt.Sprintf("approval-%d-revoked", a.ID), WorkspaceUID: a.WorkspaceUID, Workspace: a.Workspace,
		Action: ActionApprovalRevoked, Actor: r.Actor, Source: "console", Time: at, Details: details,
		Message: fmt.Sprintf("Revoked approval %d for %s %s by %s", a.ID, a.Target.Method, a.Target.URL(), r.Actor),
	}
}

func verbTitle(v string) string {
	if v == "" {
		return v
	}
	return string(v[0]-'a'+'A') + v[1:]
}
