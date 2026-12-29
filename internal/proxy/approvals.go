package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/egressrules"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/githubpolicy"
)

// Approvals are access a person granted on top of the project's fixed rules:
// broad rules (a path pattern on one host, a whole host, a wildcard domain)
// and exact approvals (one request, byte for byte). A store writes them as
// one document; the proxy only reads it, through Server.Approvals, on every
// request. In a cluster cell the store is the controller and the document is
// a live gateway file; elsewhere any store that can return the document will
// do.
//
// Approvals are off unless the pinned policy sets Config.Approvals. They
// never reach a host that carries credentials the proxy adds, a model
// provider, a vendor telemetry host, a private host exception or a host the
// platform floor denies, and they never allow plain http://, WebSockets or a
// tunnel without inspection.

// ApprovalsKey is the gateway file that holds the approvals document.
const ApprovalsKey = "egress-approvals"

// MaxExactApprovals and MaxApprovalsBytes bound the approvals document.
const (
	MaxExactApprovals = maxExactApprovals
	MaxApprovalsBytes = maxApprovalsBytes
)

const (
	maxExactApprovals  = 128
	maxApprovalsBytes  = 128 << 10
	maxApprovalBody    = 1 << 20
	maxApprovalPathLen = 8192
)

// Approvals is the approvals document.
type Approvals struct {
	// Revision increases with every change the store makes.
	Revision int64 `json:"revision"`
	// Rules are broad rules of kind path, domain or wildcard
	// (internal/egressrules), without pass-through.
	Rules []egressrules.Grant `json:"rules,omitempty"`
	// Requests are exact approvals.
	Requests []ExactApproval `json:"requests,omitempty"`
}

// ExactApproval admits one request and nothing else: the same method, host
// and path, and the same query, body and forwarded headers, compared by
// SHA-256. A request it admits is forwarded with only the headers in
// exactHeaders, so nothing outside the approved bytes leaves with it.
type ExactApproval struct {
	ID     string `json:"id"`
	Host   string `json:"host"`
	Method string `json:"method"`
	Path   string `json:"path"`
	// Query is the SHA-256 of "?" and the raw query, or of "" when the
	// request had no "?".
	Query string `json:"query"`
	// Body is the SHA-256 of the body; a body over 1 MiB never matches.
	Body string `json:"body"`
	// Headers is the SHA-256 of the forwarded headers (exactHeaders).
	Headers string `json:"headers"`
	// Expires is a Unix time; 0 means until removed.
	Expires int64  `json:"expires,omitempty"`
	Actor   string `json:"actor,omitempty"`
	Created int64  `json:"created,omitempty"`
}

// exactHeaders are the only request headers an exactly approved request
// keeps, in the order they are hashed. Sign-in headers are not among them:
// an exact approval is for an anonymous request (a download, a lookup); an
// API that needs a sign-in gets a rule.
var exactHeaders = []string{"Accept", "Accept-Encoding", "Accept-Language", "Cache-Control", "Content-Type", "If-Modified-Since", "If-None-Match", "Range", "User-Agent"}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

func hashHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// queryForm is what Query hashes: "?" and the raw query, or "" without "?".
func queryForm(u *http.Request) string {
	if u.URL.RawQuery == "" && !u.URL.ForceQuery {
		return ""
	}
	return "?" + u.URL.RawQuery
}

func headerForm(h http.Header) []byte {
	var b bytes.Buffer
	for _, name := range exactHeaders {
		for _, v := range h.Values(name) {
			b.WriteString(strings.ToLower(name))
			b.WriteByte(':')
			b.WriteString(v)
			b.WriteByte('\n')
		}
	}
	return b.Bytes()
}

// ExactRequest is the exact approval that would admit req with body to host.
// A store records it for a refused request so that approving it admits
// exactly that request.
func ExactRequest(host string, req *http.Request, body []byte) ExactApproval {
	a := ExactApproval{
		Host:    host,
		Method:  req.Method,
		Path:    req.URL.Path,
		Query:   hashHex([]byte(queryForm(req))),
		Body:    hashHex(body),
		Headers: hashHex(headerForm(req.Header)),
	}
	a.ID = a.scopeID()
	return a
}

// NewExactApproval builds an exact approval from a stored record: the host,
// method and path, and the three digests ExactRequest computed. The ID
// follows from them; Validate says whether the proxy would accept it.
func NewExactApproval(host, method, path, query, body, headers string) ExactApproval {
	a := ExactApproval{Host: host, Method: method, Path: path, Query: query, Body: body, Headers: headers}
	a.ID = a.scopeID()
	return a
}

// Validate checks an exact approval as ParseApprovals does.
func (a ExactApproval) Validate() error { return a.validate() }

func (a ExactApproval) scopeID() string {
	raw, _ := json.Marshal([]string{a.Host, a.Method, a.Path, a.Query, a.Body, a.Headers})
	return hashHex(raw)[:16]
}

func (a ExactApproval) active(now time.Time) bool {
	return a.Expires == 0 || now.Unix() < a.Expires
}

func (a ExactApproval) validate() error {
	if err := egressrules.ValidHost(a.Host); err != nil {
		return err
	}
	if !approvalMethod(a.Method) {
		return errors.New("exact approval: unsupported method")
	}
	if !approvalPath(a.Path) {
		return errors.New("exact approval: invalid path")
	}
	if !sha256Hex.MatchString(a.Query) || !sha256Hex.MatchString(a.Body) || !sha256Hex.MatchString(a.Headers) {
		return errors.New("exact approval: digests are lower-case SHA-256 hex")
	}
	if a.Expires < 0 || a.Created < 0 {
		return errors.New("exact approval: invalid time")
	}
	if a.ID != a.scopeID() {
		return errors.New("exact approval: ID does not match its scope")
	}
	return nil
}

// approvalPath: the paths an exact approval may name.
func approvalPath(p string) bool {
	return strings.HasPrefix(p, "/") && len(p) <= maxApprovalPathLen && pathSafe(p) && !strings.ContainsAny(p, "%?#") && strings.IndexFunc(p, func(r rune) bool { return r < 0x21 || r == 0x7f }) < 0
}

// approvalMethod: the methods an exact approval may name.
func approvalMethod(m string) bool {
	return slices.Contains(egressrules.Methods, m)
}

// ParseApprovals reads and checks an approvals document. Empty input is an
// empty document. Any invalid entry rejects the whole document, so a store
// bug never half-applies.
func ParseApprovals(raw []byte) (*Approvals, error) {
	a := &Approvals{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return a, nil
	}
	if len(raw) > maxApprovalsBytes {
		return nil, errors.New("approvals document too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(a); err != nil {
		return nil, errors.New("approvals document is not valid JSON")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("approvals document has trailing data")
	}
	if a.Revision < 0 || len(a.Rules) > egressrules.MaxGrants || len(a.Requests) > maxExactApprovals {
		return nil, errors.New("approvals document out of bounds")
	}
	for _, g := range a.Rules {
		if err := egressrules.Validate(g); err != nil {
			return nil, err
		}
		switch g.Kind {
		case egressrules.KindPath, egressrules.KindDomain, egressrules.KindWildcard:
		default:
			// GitHub hosts carry brokered credentials; they keep their own policy.
			return nil, errors.New("approvals: only path, domain and wildcard rules")
		}
		if g.Passthrough {
			return nil, errors.New("approvals: pass-through is not supported")
		}
	}
	for _, r := range a.Requests {
		if err := r.validate(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// approvals returns the current document, or nil when approvals are off or
// the document cannot be read. Nil admits nothing; with the runtime guard on,
// an unreadable or invalid document also quarantines the proxy.
func (s *Server) approvals() *Approvals {
	if !s.Config.Approvals || s.Approvals == nil {
		return nil
	}
	raw, err := s.Approvals()
	if err != nil || len(raw) > maxApprovalsBytes {
		return nil
	}
	sum := sha256.Sum256(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.approvalsDoc != nil && s.approvalsSum == sum {
		return s.approvalsDoc
	}
	a, err := ParseApprovals(raw)
	if err != nil {
		return nil
	}
	s.approvalsSum, s.approvalsDoc = sum, a
	return a
}

// approvable reports whether approvals may admit anything for host at all.
// Only a canonical name qualifies: the rule matcher ignores case and a
// trailing dot, the checks below compare names as written, so
// "api.example.com." must not pass them as a different host.
func (s *Server) approvable(host string) bool {
	return ApprovalHostAllowed(s.Config, host) && !s.credentialHost(host)
}

// ApprovalHostAllowed reports whether an approval may ever name host under
// policy c, judged from the policy alone: a canonical public name that the
// platform floor does not deny and that is not a model provider, a GitHub
// host, the reader, a vendor telemetry host or a private host exception. The
// proxy adds the hosts its live state protects (API providers, brokered
// GitHub); the controller uses this to decide which approved names the
// network policy lists.
func ApprovalHostAllowed(c Config, host string) bool {
	return egressrules.ValidHost(host) == nil &&
		!PlatformDenied(c.Platform, host) &&
		!deniedBelow(c.Platform.DenyAlways, host) &&
		!(c.Reader != nil && host == c.Reader.Host) &&
		providerForHost(host) == "" &&
		!slices.Contains(ManagedProviderHosts(), host) &&
		!slices.Contains(githubpolicy.Hosts, host) &&
		!slices.Contains(VendorTelemetryHosts(), host) &&
		!slices.Contains(c.PrivateHosts, host)
}

// protectedHosts are the fixed names no approval reaches (ApprovalHostAllowed).
func protectedHosts(c Config) []string {
	hosts := append(append(append(append([]string{}, ManagedProviderHosts()...), githubpolicy.Hosts...), VendorTelemetryHosts()...), c.PrivateHosts...)
	for host := range providerHosts {
		hosts = append(hosts, host)
	}
	if c.Reader != nil {
		hosts = append(hosts, c.Reader.Host)
	}
	return hosts
}

// WildcardApprovalAllowed reports whether a wildcard approval over base may
// be listed in the network policy: base itself is allowed and no protected
// host or denied name lies below it.
func WildcardApprovalAllowed(c Config, base string) bool {
	if !ApprovalHostAllowed(c, base) {
		return false
	}
	for _, host := range append(protectedHosts(c), c.Platform.DenyAlways...) {
		host = strings.TrimPrefix(host, "*.")
		if host == base || strings.HasSuffix(host, "."+base) {
			return false
		}
	}
	return true
}

// ApprovalNetworkHosts lists the names the network policy must admit for the
// approvals in a under policy c, sorted and without repeats: each exact
// approval's host, each path and domain rule's host, and for a wildcard rule
// "*.base" (plus base with Apex). The network layer's "*." matches one label
// only, so a wildcard approval reaches every depth at the proxy but one
// label through the network policy: deeper names stay refused. Names no
// approval may reach are left out, and so is a wildcard over a protected or
// denied name.
func ApprovalNetworkHosts(c Config, a *Approvals) []string {
	if a == nil {
		return nil
	}
	seen := map[string]bool{}
	add := func(host string) {
		if ApprovalHostAllowed(c, host) {
			seen[host] = true
		}
	}
	now := time.Now()
	for _, g := range a.Rules {
		if !g.Active(now) {
			continue
		}
		if base, ok := strings.CutPrefix(g.Host, "*."); ok {
			if g.Kind == egressrules.KindWildcard && WildcardApprovalAllowed(c, base) {
				seen[g.Host] = true
				if g.Apex {
					seen[base] = true
				}
			}
			continue
		}
		add(g.Host)
	}
	for _, r := range a.Requests {
		if r.active(now) {
			add(r.Host)
		}
	}
	out := make([]string, 0, len(seen))
	for host := range seen {
		out = append(out, host)
	}
	slices.Sort(out)
	return out
}

// deniedBelow reports whether a denied "*.domain" covers host at any depth.
// The floor itself matches one label, but an approval wildcard reaches every
// depth, so approvals treat a denied wildcard as covering everything below.
func deniedBelow(deny []string, host string) bool {
	for _, pattern := range deny {
		if base, ok := strings.CutPrefix(pattern, "*."); ok && strings.HasSuffix(host, "."+base) {
			return true
		}
	}
	return false
}

// approvedHost reports whether some approval could admit a request to host.
// It is a name comparison only: the CONNECT check uses it before any lookup.
func (s *Server) approvedHost(host string) bool {
	a := s.approvals()
	if a == nil || !s.approvable(host) {
		return false
	}
	now := time.Now()
	if _, ok := egressrules.MatchHost(a.Rules, host, now); ok {
		return true
	}
	for _, r := range a.Requests {
		if r.Host == host && r.active(now) {
			return true
		}
	}
	return false
}

// ruleApproved reports whether a broad rule admits method and path on host.
func (s *Server) ruleApproved(host, method, path string) bool {
	a := s.approvals()
	if a == nil || !s.approvable(host) || !pathSafe(path) || !approvalMethod(method) {
		return false
	}
	_, _, ok := egressrules.Match(a.Rules, egressrules.Request{Scheme: "https", Port: 443, Host: host, Method: method, Path: path}, time.Now())
	return ok
}

// exactApproved reports whether an exact approval admits req. It reads up to
// 1 MiB of the body to compare it; when the request is admitted the body is
// replaced by the bytes read, otherwise they are put back in front of the
// rest, so the refusal list hashes the same body.
func (s *Server) exactApproved(host string, req *http.Request) bool {
	a := s.approvals()
	if a == nil || !s.approvable(host) {
		return false
	}
	now := time.Now()
	candidate := false
	for _, r := range a.Requests {
		if r.Host == host && r.Method == req.Method && r.Path == req.URL.Path && r.active(now) {
			candidate = true
			break
		}
	}
	if !candidate || req.ContentLength > maxApprovalBody {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxApprovalBody+1))
	if err != nil || len(body) > maxApprovalBody {
		req.Body = readCloser{io.MultiReader(bytes.NewReader(body), req.Body), req.Body}
		return false
	}
	want := ExactRequest(host, req, body)
	for _, r := range a.Requests {
		if r.ID == want.ID && r.active(now) {
			req.Body.Close()
			req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			if len(body) == 0 {
				req.Body = http.NoBody
			}
			return true
		}
	}
	req.Body = readCloser{bytes.NewReader(body), req.Body}
	return false
}

// readCloser reads from Reader and closes the original body.
type readCloser struct {
	io.Reader
	io.Closer
}

// keepExactHeaders removes every header an exact approval did not cover, and
// all trailers.
func keepExactHeaders(req *http.Request) {
	for name := range req.Header {
		if !slices.Contains(exactHeaders, name) {
			delete(req.Header, name)
		}
	}
	req.Trailer = nil
}
