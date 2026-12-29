// Package egressrules decides whether an inspected web request matches one of
// the operator's broad web rules: a path pattern on one host, a whole host, a
// wildcard domain (*.example.com) or a GitHub project.
//
// The package has no dependency on a proxy or a store: it takes a request's
// scheme, port, host, method and escaped path and a list of grants, and says
// which grant (if any) allows it. Storage, approval UI and audit stay with the
// caller, so the cell proxy (internal/proxy) and any other egress proxy can
// share the same rules.
//
// Path patterns use one syntax: "/" separated segments, where a segment is a
// literal, may contain "*" (any characters inside that one segment), or is
// "**" (zero or more whole segments). "/v1/*/models" matches
// "/v1/gpt/models"; "/repos/**" matches "/repos" and everything below it.
// A pattern whose last segment has a "*" also covers everything below that
// segment: "/v2/wazuh/*" matches "/v2/wazuh/x" and "/v2/wazuh/x/y/z", not
// "/v2/wazuh". A pattern without "*" matches exactly that path. Trailing and doubled
// slashes are ignored. Requests are normalized before matching (see
// NormalizePath), so "/a/../b" is "/b" and cannot match "/a/**".
package egressrules

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Grant kinds. A grant is what the operator approves and sees as one entry;
// Rules expands it into the host/path/method rules the proxy matches.
const (
	KindPath        = "path"         // one host, one path pattern
	KindDomain      = "domain"       // one host, every path
	KindWildcard    = "wildcard"     // every subdomain of a domain, every path
	KindGitHubRepo  = "github-repo"  // github.com/OWNER/REPO
	KindGitHubOwner = "github-owner" // github.com/OWNER/*
)

// Methods are the HTTP methods a rule may list. AnyMethod covers these and
// every other method.
var Methods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}

// Limits keep a policy small enough to review and to match on every request.
const (
	MaxGrants       = 128
	maxPatternBytes = 512
	maxSegments     = 32
	maxDoubleStars  = 4
	maxPathBytes    = 8192
)

// Grant is one operator approval. Field names stay without JSON tags: stored
// grants use Go's default field names, and changing them would break existing
// stores.
type Grant struct {
	ID   string
	Kind string
	// Host is the exact host for path and domain grants and "*.example.com"
	// for a wildcard grant. GitHub grants leave it empty.
	Host string
	// Path is the pattern of a path grant; empty for every other kind.
	Path string
	// Methods lists the allowed methods; empty only when AnyMethod is set.
	// GitHub grants leave both empty: Write decides their methods.
	Methods   []string `json:",omitempty"`
	AnyMethod bool     `json:",omitempty"`
	// Apex also allows the wildcard's base domain itself (example.com for
	// *.example.com). Without it a wildcard matches subdomains only.
	Apex  bool   `json:",omitempty"`
	Owner string `json:",omitempty"`
	Repo  string `json:",omitempty"`
	// Write adds git push and the repository's API write methods.
	Write bool `json:",omitempty"`
	// Passthrough forwards HTTPS to the host without TLS inspection: the
	// proxy sees only the name (CONNECT authority and TLS SNI), never paths,
	// methods or content. Only whole-domain or wildcard any-method grants may
	// set it, never over shared hosting (see Validate).
	Passthrough bool `json:",omitempty"`
	// Expires is a Unix time; 0 means the grant stays until removed.
	Expires int64 `json:",omitempty"`
	// Source labels a grant that a sync keeps in step with a file in Git,
	// such as "git:reference-sources.yaml#cilium" (FromGit). Empty for rules
	// added in the console. It is part of the ID, so a Git rule and a rule
	// added by hand with the same scope are separate entries.
	Source  string `json:",omitempty"`
	Actor   string
	Created int64
}

// GitSourcePrefix starts the Source of every grant managed from Git.
const GitSourcePrefix = "git:"

var sourceRE = regexp.MustCompile(`^git:[A-Za-z0-9._/-]{1,96}#[a-z0-9][a-z0-9.+-]{0,63}$`)

// FromGit reports whether a sync from Git manages the grant: the console
// cannot remove it, and the next sync restores it if a rollback or the JSON
// editor dropped it.
func (g Grant) FromGit() bool { return strings.HasPrefix(g.Source, GitSourcePrefix) }

// Rule is one expanded match: an exact host or "*.suffix", a path pattern and
// methods (nil means any method).
type Rule struct {
	Host     string
	Path     string
	Methods  []string
	FoldCase bool   // GitHub owner and repository names are case-insensitive
	Purpose  string // why the rule exists, for the console
}

// Request is the inspected request. Path is the escaped path without query.
type Request struct {
	Scheme, Host, Method, Path string
	Port                       int
}

// Active reports whether the grant has not expired at now.
func (g Grant) Active(now time.Time) bool { return g.Expires == 0 || now.Unix() < g.Expires }

var hostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// Normalize canonicalizes a grant the operator submitted (lower-case host,
// sorted methods, canonical pattern, ".git" removed) and sets its ID. The ID
// depends only on what the grant allows, so approving the same scope again
// replaces the earlier grant (for example with a new expiry).
func Normalize(g Grant) (Grant, error) {
	g.Kind = strings.TrimSpace(g.Kind)
	g.Host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(g.Host)), ".")
	g.Owner = strings.TrimSpace(g.Owner)
	g.Repo = strings.TrimSuffix(strings.TrimSpace(g.Repo), ".git")
	if g.Kind == KindPath {
		p, err := CanonicalPattern(g.Path)
		if err != nil {
			return g, err
		}
		g.Path = p
	}
	if g.AnyMethod {
		g.Methods = nil
	} else {
		methods := []string{}
		for _, m := range g.Methods {
			m = strings.ToUpper(strings.TrimSpace(m))
			if !slices.Contains(methods, m) {
				methods = append(methods, m)
			}
		}
		slices.SortFunc(methods, func(a, b string) int { return slices.Index(Methods, a) - slices.Index(Methods, b) })
		g.Methods = methods
	}
	if g.Kind != KindWildcard {
		g.Apex = false
	}
	g.ID = grantID(g)
	return g, Validate(g)
}

func grantID(g Grant) string {
	methods := g.Methods
	if len(methods) == 0 {
		methods = nil // an empty list and a missing one are the same scope
	}
	scope := []any{g.Kind, g.Host, g.Path, methods, g.AnyMethod, g.Apex, strings.ToLower(g.Owner), strings.ToLower(g.Repo), g.Write}
	if g.Passthrough {
		scope = append(scope, "passthrough")
	}
	if g.Source != "" {
		scope = append(scope, "source", g.Source)
	}
	raw, _ := json.Marshal(scope)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// Validate checks a stored grant: its structure, its ID, and that a wildcard
// is not over a public suffix or a shared hosting platform.
func Validate(g Grant) error {
	if g.Expires < 0 || g.Created < 0 {
		return errors.New("invalid rule time")
	}
	switch g.Kind {
	case KindPath, KindDomain:
		if err := ValidHost(g.Host); err != nil {
			return err
		}
		if g.Kind == KindDomain && g.Path != "" {
			return errors.New("a domain rule covers every path; leave the path empty")
		}
		if g.Kind == KindPath {
			if p, err := CanonicalPattern(g.Path); err != nil {
				return err
			} else if p != g.Path {
				return errors.New("path pattern is not canonical")
			}
		}
	case KindWildcard:
		base, ok := strings.CutPrefix(g.Host, "*.")
		if !ok {
			return errors.New("a wildcard rule is written *.example.com")
		}
		if err := WildcardAllowed(base); err != nil {
			return err
		}
		if g.Path != "" {
			return errors.New("a wildcard rule covers every path; leave the path empty")
		}
	case KindGitHubRepo, KindGitHubOwner:
		if g.Host != "" || g.Path != "" || len(g.Methods) > 0 || g.AnyMethod || g.Apex {
			return errors.New("a GitHub rule takes only an owner, a repository and read or write")
		}
		if !githubOwnerRE.MatchString(g.Owner) {
			return errors.New("invalid GitHub owner")
		}
		if g.Kind == KindGitHubRepo && !validRepo(g.Repo) {
			return errors.New("invalid GitHub repository name")
		}
		if g.Kind == KindGitHubOwner && g.Repo != "" {
			return errors.New("an owner rule has no repository")
		}
	default:
		return errors.New("unknown rule kind")
	}
	if g.Kind != KindGitHubRepo && g.Kind != KindGitHubOwner {
		if g.Owner != "" || g.Repo != "" || g.Write {
			return errors.New("only GitHub rules take an owner, repository or write")
		}
		if g.AnyMethod && len(g.Methods) > 0 {
			return errors.New("choose methods or any method, not both")
		}
		if !g.AnyMethod && len(g.Methods) == 0 {
			return errors.New("choose at least one HTTP method or any method")
		}
		for i, m := range g.Methods {
			if !slices.Contains(Methods, m) || slices.Index(g.Methods, m) != i {
				return errors.New("invalid or repeated HTTP method")
			}
		}
	}
	if g.Kind != KindWildcard && g.Apex {
		return errors.New("only a wildcard rule can include its base domain")
	}
	if g.Passthrough {
		if (g.Kind != KindDomain && g.Kind != KindWildcard) || !g.AnyMethod {
			return errors.New("pass-through without inspection is only for a whole domain or wildcard with any method and any path")
		}
		if g.Kind == KindDomain && OnSharedPlatform(g.Host) {
			return errors.New(g.Host + " is on a shared hosting platform; it cannot pass through without inspection")
		}
	}
	if g.Source != "" && !sourceRE.MatchString(g.Source) {
		return errors.New("a rule source is git:FILE#NAME")
	}
	if g.ID != grantID(g) {
		return errors.New("rule ID does not match its scope")
	}
	return nil
}

// ValidHost accepts a public DNS name: lower case, at least two labels, not an
// IP address and not an ICANN public suffix such as "co.uk" on its own.
// Private and cluster destinations are refused later by address, whatever the
// name is; this only keeps rules readable and meaningful.
func ValidHost(host string) error {
	if len(host) > 253 || !hostRE.MatchString(host) || net.ParseIP(host) != nil {
		return errors.New("a rule needs one exact DNS host name, such as api.example.com")
	}
	ps, icann := publicSuffix(host)
	if !icann && !strings.Contains(ps, ".") {
		return errors.New("this is not a public internet name")
	}
	if ps == host && icann {
		return errors.New("this is a top-level public suffix, not a site")
	}
	return nil
}

func validRepo(repo string) bool {
	return githubRepoRE.MatchString(repo) && repo != "." && repo != ".."
}

// CanonicalPattern validates a path pattern and returns its canonical form:
// a leading "/", single slashes, no trailing slash.
func CanonicalPattern(p string) (string, error) {
	p = strings.TrimSpace(p)
	if !strings.HasPrefix(p, "/") || len(p) > maxPatternBytes {
		return "", errors.New("a path pattern starts with / and is at most 512 characters")
	}
	for _, r := range p {
		if r < 0x21 || r == 0x7f || strings.ContainsRune(`%\?#[]{}`, r) {
			return "", errors.New(`a path pattern cannot contain spaces, control characters or any of % \ ? # [ ] { }`)
		}
	}
	segments := strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
	if len(segments) > maxSegments {
		return "", errors.New("a path pattern has at most 32 segments")
	}
	stars := 0
	for _, s := range segments {
		base, _, _ := strings.Cut(s, ";")
		if base == "." || base == ".." {
			return "", errors.New("a path pattern cannot contain . or .. segments")
		}
		if s == "**" {
			stars++
			continue
		}
		if strings.Contains(s, "**") {
			return "", errors.New("** must be a whole segment, as in /repos/**")
		}
	}
	if stars > maxDoubleStars {
		return "", errors.New("a path pattern has at most four ** segments")
	}
	return "/" + strings.Join(segments, "/"), nil
}

// Segment is one normalized path segment. Opaque segments held an encoded
// "/" or "%"; a server may read them as more than one segment, so only "**"
// can match them.
type Segment struct {
	Value  string
	Opaque bool
}

// NormalizePath decodes and normalizes an escaped request path for matching:
// each segment is percent-decoded once, empty segments ("//") and "." are
// dropped and ".." removes the previous segment. It refuses paths that climb
// above "/", contain control characters or backslashes, or hide a dot segment
// behind an encoded slash, a second encoding or a ";" parameter. A refused path
// matches no broad rule.
func NormalizePath(escaped string) ([]Segment, error) {
	if escaped == "" {
		escaped = "/"
	}
	if !strings.HasPrefix(escaped, "/") || len(escaped) > maxPathBytes {
		return nil, errors.New("path must start with /")
	}
	out := []Segment{}
	for _, raw := range strings.Split(escaped[1:], "/") {
		if raw == "" {
			continue
		}
		v, err := url.PathUnescape(raw)
		if err != nil {
			return nil, errors.New("malformed percent-encoding")
		}
		if strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }) {
			return nil, errors.New("control character or backslash in path")
		}
		opaque := strings.ContainsAny(v, "/%")
		if opaque {
			check := v
			if again, err := url.PathUnescape(v); err == nil {
				check = again
			}
			for _, part := range strings.FieldsFunc(check, func(r rune) bool { return r == '/' || r == '\\' }) {
				if dotSegment(part) {
					return nil, errors.New("encoded dot segment")
				}
			}
		}
		switch {
		case v == ".":
			continue
		case v == "..":
			if len(out) == 0 {
				return nil, errors.New("path climbs above /")
			}
			out = out[:len(out)-1]
			continue
		case dotSegment(v):
			// "..;x" is ".." to servlet containers.
			return nil, errors.New("dot segment with parameters")
		}
		out = append(out, Segment{Value: v, Opaque: opaque})
	}
	return out, nil
}

func dotSegment(s string) bool {
	base, _, _ := strings.Cut(s, ";")
	return base == "." || base == ".."
}

// CoversBelow reports whether a pattern's last segment has a "*" (and is not
// "**"), so it also covers everything below that segment, as if "/**"
// followed: an operator writing "/v2/wazuh/*" means everything under
// /v2/wazuh/.
func CoversBelow(pattern string) bool {
	last := pattern[strings.LastIndex(pattern, "/")+1:]
	return last != "**" && strings.Contains(last, "*")
}

// MatchPath reports whether normalized segments match a canonical pattern.
func MatchPath(pattern string, segments []Segment, fold bool) bool {
	pat := strings.FieldsFunc(pattern, func(r rune) bool { return r == '/' })
	if CoversBelow(pattern) {
		pat = append(pat, "**")
	}
	if fold {
		for i := range pat {
			pat[i] = strings.ToLower(pat[i])
		}
	}
	memo := make([]int8, (len(pat)+1)*(len(segments)+1))
	var match func(i, j int) bool
	match = func(i, j int) bool {
		k := i*(len(segments)+1) + j
		if memo[k] != 0 {
			return memo[k] > 0
		}
		ok := false
		switch {
		case i == len(pat):
			ok = j == len(segments)
		case pat[i] == "**":
			ok = match(i+1, j) || (j < len(segments) && match(i, j+1))
		case j < len(segments) && !segments[j].Opaque:
			value := segments[j].Value
			if fold {
				value = strings.ToLower(value)
			}
			// path.Match gives "*" its usual meaning inside one segment; the
			// pattern syntax excludes its other metacharacters.
			matched, err := path.Match(pat[i], value)
			ok = err == nil && matched && match(i+1, j+1)
		}
		memo[k] = -1
		if ok {
			memo[k] = 1
		}
		return ok
	}
	return match(0, 0)
}

// Rules expands a grant into the rules it allows.
func (g Grant) Rules() []Rule {
	var methods []string
	if !g.AnyMethod {
		methods = g.Methods
	}
	switch g.Kind {
	case KindPath:
		return []Rule{{Host: g.Host, Path: g.Path, Methods: methods, Purpose: "path pattern"}}
	case KindDomain:
		return []Rule{{Host: g.Host, Path: "/**", Methods: methods, Purpose: "every path"}}
	case KindWildcard:
		rules := []Rule{{Host: g.Host, Path: "/**", Methods: methods, Purpose: "every subdomain, every path"}}
		if g.Apex {
			rules = append(rules, Rule{Host: strings.TrimPrefix(g.Host, "*."), Path: "/**", Methods: methods, Purpose: "the base domain, every path"})
		}
		return rules
	case KindGitHubRepo:
		return githubRules(g.Owner, g.Repo, g.Write)
	case KindGitHubOwner:
		return githubRules(g.Owner, "", g.Write)
	}
	return nil
}

// hostMatches compares a request host with an exact or "*.suffix" rule host.
// A wildcard never matches inside a public suffix below its base, such as a
// tenant zone on a hosting platform the Public Suffix List names.
func hostMatches(rule, host string) bool {
	base, wildcard := strings.CutPrefix(rule, "*.")
	if !wildcard {
		return rule == host
	}
	if !strings.HasSuffix(host, "."+base) || WildcardAllowed(base) != nil {
		return false
	}
	ps, _ := publicSuffix(host)
	return ps != base && !strings.HasSuffix(ps, "."+base)
}

// Match returns the first active grant, and its rule, that allows the request.
// Only HTTPS on 443 and HTTP on 80 match; other ports need an exact approval.
func Match(grants []Grant, r Request, now time.Time) (Grant, Rule, bool) {
	if !(r.Scheme == "https" && r.Port == 443) && !(r.Scheme == "http" && r.Port == 80) {
		return Grant{}, Rule{}, false
	}
	host := strings.TrimSuffix(strings.ToLower(r.Host), ".")
	segments, err := NormalizePath(r.Path)
	if err != nil {
		return Grant{}, Rule{}, false
	}
	for _, g := range grants {
		if !g.Active(now) || Validate(g) != nil {
			continue
		}
		for _, rule := range g.Rules() {
			if !hostMatches(rule.Host, host) {
				continue
			}
			if rule.Methods != nil && !slices.Contains(rule.Methods, r.Method) {
				continue
			}
			if MatchPath(rule.Path, segments, rule.FoldCase) {
				return g, rule, true
			}
		}
	}
	return Grant{}, Rule{}, false
}

// MatchHost returns the first active grant that covers host for some method
// and path. A proxy uses it to decide a CONNECT before any DNS lookup: a name
// no grant could allow is refused without being resolved.
func MatchHost(grants []Grant, host string, now time.Time) (Grant, bool) {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, g := range grants {
		if !g.Active(now) || Validate(g) != nil {
			continue
		}
		for _, rule := range g.Rules() {
			if hostMatches(rule.Host, host) {
				return g, true
			}
		}
	}
	return Grant{}, false
}

// MatchPassthrough returns the first active pass-through grant for an HTTPS
// CONNECT to host on port 443. The caller still refuses private destinations
// and must check that the TLS SNI names the same host.
func MatchPassthrough(grants []Grant, host string, port int, now time.Time) (Grant, bool) {
	if port != 443 {
		return Grant{}, false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ValidHost(host) != nil {
		return Grant{}, false
	}
	for _, g := range grants {
		if !g.Passthrough || !g.Active(now) || Validate(g) != nil {
			continue
		}
		for _, rule := range g.Rules() {
			if hostMatches(rule.Host, host) && !OnSharedPlatform(host) {
				return g, true
			}
		}
	}
	return Grant{}, false
}
