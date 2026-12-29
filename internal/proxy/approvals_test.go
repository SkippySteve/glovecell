package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/egressrules"
)

// approvalsStore stands in for the store: the test changes the document
// between requests and the proxy reads it on every request.
type approvalsStore struct {
	mu  sync.Mutex
	raw []byte
}

func (a *approvalsStore) set(t *testing.T, doc Approvals) {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseApprovals(raw); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.raw = raw
	a.mu.Unlock()
}

func (a *approvalsStore) read() ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.raw, nil
}

func approvalGrant(t *testing.T, g egressrules.Grant) egressrules.Grant {
	t.Helper()
	out, err := egressrules.Normalize(g)
	if err != nil {
		t.Fatalf("%+v: %v", g, err)
	}
	return out
}

// fixedRules is the project's own policy in these tests; approvals add to it.
var fixedRules = []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/v1/"}}}

func approvalsHarness(t *testing.T, cfg Config) (*conformance, *approvalsStore) {
	t.Helper()
	if cfg.Rules == nil {
		cfg.Rules = fixedRules
	}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), true)
	store := &approvalsStore{}
	c.proxy.Approvals = store.read
	return c, store
}

func connectStatus(t *testing.T, c *conformance, target string) int {
	t.Helper()
	raw, err := net.Dial("tcp", c.proxyURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(raw, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(raw), nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode
}

// Approvals stay off until the pinned policy turns them on, whatever the
// store holds.
func TestApprovalsOffUnlessPolicyEnables(t *testing.T) {
	c, store := approvalsHarness(t, Config{})
	store.set(t, Approvals{Revision: 1, Rules: []egressrules.Grant{approvalGrant(t, egressrules.Grant{Kind: egressrules.KindDomain, Host: "docs.example.org", AnyMethod: true})}})
	if status := connectStatus(t, c, "docs.example.org:443"); status != 403 {
		t.Fatalf("CONNECT with approvals off: %d", status)
	}
	if _, err := c.client(t, false).Get("https://docs.example.org/"); err == nil {
		t.Fatal("request admitted with approvals off")
	}
}

// Broad rules: a path pattern (one segment wildcard, a trailing "*" that
// covers everything below), a whole host and a wildcard domain. A change in
// the store applies to the next request, and an expired rule admits nothing.
func TestApprovalRulesApplyLive(t *testing.T) {
	rules := []egressrules.Grant{
		approvalGrant(t, egressrules.Grant{Kind: egressrules.KindPath, Host: "models.example.net", Path: "/v2/*/models", Methods: []string{"GET"}}),
		approvalGrant(t, egressrules.Grant{Kind: egressrules.KindPath, Host: "files.example.net", Path: "/pub/*", Methods: []string{"GET"}}),
		approvalGrant(t, egressrules.Grant{Kind: egressrules.KindDomain, Host: "docs.example.org", Methods: []string{"GET", "HEAD"}}),
		approvalGrant(t, egressrules.Grant{Kind: egressrules.KindWildcard, Host: "*.cdn.example.com", Methods: []string{"GET"}}),
	}
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName[h2], func(t *testing.T) {
			c, store := approvalsHarness(t, Config{Approvals: true})
			store.set(t, Approvals{Revision: 1, Rules: rules})
			client := c.client(t, h2)
			do := func(method, url string) (int, error) {
				req, _ := http.NewRequest(method, url, nil)
				res, err := client.Do(req)
				if err != nil {
					return 0, err
				}
				res.Body.Close()
				return res.StatusCode, nil
			}
			for _, url := range []string{
				"https://models.example.net/v2/gpt/models",
				"https://files.example.net/pub/a/b/c.tar.gz",
				"https://docs.example.org/guide/intro",
				"https://a.b.cdn.example.com/lib.js",
				"https://api.example.com/v1/fixed", // the fixed rules still apply
			} {
				if status, err := do("GET", url); err != nil || status != 200 {
					t.Errorf("GET %s: %d %v", url, status, err)
				}
			}
			for _, tc := range []struct{ method, url string }{
				{"POST", "https://docs.example.org/guide/intro"},
				{"GET", "https://models.example.net/v2/gpt/models/extra"},
				{"GET", "https://files.example.net/pub"},
				{"GET", "https://files.example.net/private/x"},
			} {
				if status, err := do(tc.method, tc.url); err != nil || status != 403 {
					t.Errorf("%s %s: %d %v, want 403", tc.method, tc.url, status, err)
				}
			}
			// No apex without Apex, and no host no rule names: refused at CONNECT.
			for _, url := range []string{"https://cdn.example.com/", "https://other.example.org/"} {
				if _, err := do("GET", url); err == nil {
					t.Errorf("GET %s admitted", url)
				}
			}
			// Remove the docs rule: the next request is refused, no restart.
			store.set(t, Approvals{Revision: 2, Rules: rules[:2]})
			client.Transport.(*http.Transport).CloseIdleConnections()
			if _, err := do("GET", "https://docs.example.org/guide/intro"); err == nil {
				t.Error("removed rule still admits")
			}
			expired := rules[3]
			expired.Expires = time.Now().Add(-time.Minute).Unix()
			store.set(t, Approvals{Revision: 3, Rules: []egressrules.Grant{expired}})
			if _, err := do("GET", "https://a.cdn.example.com/lib.js"); err == nil {
				t.Error("expired rule admits")
			}
		})
	}
}

// Approvals never reach hosts where the proxy adds credentials, model
// providers, vendor telemetry, private host exceptions or hosts the platform
// floor denies, even under an any-method wildcard.
func TestApprovalsNeverReachProtectedHosts(t *testing.T) {
	cfg := Config{
		Approvals:    true,
		Rules:        fixedRules,
		PrivateHosts: []string{"intranet.example.com"},
		Reader:       nil,
		Platform:     PlatformFloors{DenyAlways: []string{"blocked.example.com", "*.floor.example.com"}},
	}
	c, store := approvalsHarness(t, cfg)
	var rules []egressrules.Grant
	protected := []string{"api.anthropic.com", "chatgpt.com", "ab.chatgpt.com", "github.com", "api.github.com", "intranet.example.com", "blocked.example.com", "api.meta.ai"}
	for _, host := range protected {
		rules = append(rules, approvalGrant(t, egressrules.Grant{Kind: egressrules.KindDomain, Host: host, AnyMethod: true}))
	}
	rules = append(rules,
		approvalGrant(t, egressrules.Grant{Kind: egressrules.KindWildcard, Host: "*.example.com", AnyMethod: true}),
		approvalGrant(t, egressrules.Grant{Kind: egressrules.KindWildcard, Host: "*.anthropic.com", AnyMethod: true, Apex: true}),
	)
	var requests []ExactApproval
	for _, host := range protected {
		req, _ := http.NewRequest("GET", "https://"+host+"/", nil)
		requests = append(requests, ExactRequest(host, req, nil))
	}
	store.set(t, Approvals{Revision: 1, Rules: rules, Requests: requests})
	// A trailing dot or upper case names the same host; a denied wildcard
	// covers every depth below it, as approval wildcards do.
	variants := []string{"x.floor.example.com", "a.b.floor.example.com"}
	for _, host := range protected {
		variants = append(variants, host, host+".", strings.ToUpper(host))
	}
	for _, host := range variants {
		req, _ := http.NewRequest("GET", "https://"+host+"/", nil)
		if c.proxy.approvedHost(host) || c.proxy.ruleApproved(host, "GET", "/") || c.proxy.exactApproved(host, req) {
			t.Errorf("approval admits protected host %s", host)
		}
	}
	for _, target := range []string{"api.anthropic.com.:443", "blocked.example.com.:443", "intranet.example.com.:443", "a.b.floor.example.com:443"} {
		if status := connectStatus(t, c, target); status != 403 {
			t.Errorf("CONNECT %s through an approval: %d", target, status)
		}
	}
	if !c.proxy.approvedHost("www.example.com") || !c.proxy.approvedHost("console.anthropic.com") {
		t.Fatal("wildcards should still admit other hosts")
	}
	if status := connectStatus(t, c, "intranet.example.com:443"); status != 403 {
		t.Fatalf("CONNECT to a private host exception through an approval: %d", status)
	}
}

// Class: lookup before authorization, with approvals on. A name no approval
// covers is refused at CONNECT without a lookup or a leaf certificate.
func TestApprovalsNoLookupBeforeAuthorization(t *testing.T) {
	c, store := approvalsHarness(t, Config{Approvals: true})
	store.set(t, Approvals{Revision: 1, Rules: []egressrules.Grant{approvalGrant(t, egressrules.Grant{Kind: egressrules.KindWildcard, Host: "*.docs.example.org", Methods: []string{"GET"}})}})
	var dials atomic.Int32
	dial := c.proxy.Transport.DialContext
	c.proxy.Transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		return dial(ctx, network, address)
	}
	for _, target := range []string{"c2lnbmFs.0001.exfil.example.net:443", "docs.example.org:443", "docs.example.org.exfil.example.net:443"} {
		if status := connectStatus(t, c, target); status != 403 {
			t.Errorf("CONNECT %s: %d", target, status)
		}
	}
	c.proxy.mu.Lock()
	minted := len(c.proxy.certs)
	c.proxy.mu.Unlock()
	if dials.Load() != 0 || minted != 0 {
		t.Fatalf("refused names: %d dials, %d leaf certificates", dials.Load(), minted)
	}
}

// Class: reusable approvals. An exact approval admits only the same method,
// path, raw query, body and forwarded headers; the request goes out with only
// those headers and no trailers, so nothing outside the approved bytes leaves.
func TestExactApprovals(t *testing.T) {
	const host = "hooks.example.net"
	body := []byte(`{"event":"build","ok":true}`)
	newReq := func(method, url string, body []byte, extra http.Header) *http.Request {
		req, _ := http.NewRequest(method, url, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "builder/1.0")
		req.Header.Set("Accept-Encoding", "identity")
		for k, v := range extra {
			req.Header[k] = v
		}
		return req
	}
	approve := func(method, url string, body []byte) ExactApproval {
		req := newReq(method, url, body, nil)
		req.Host = host
		return ExactRequest(host, req, body)
	}
	exact := approve("POST", "https://"+host+"/v1/send?ref=main", body)
	noQuery := approve("GET", "https://"+host+"/status", nil)
	big := bytes.Repeat([]byte("a"), maxApprovalBody+1)
	tooBig := approve("POST", "https://"+host+"/v1/upload", big)
	expired := approve("GET", "https://"+host+"/old", nil)
	expired.Expires = time.Now().Add(-time.Minute).Unix()

	for _, h2 := range []bool{false, true} {
		t.Run(protocolName[h2], func(t *testing.T) {
			c, store := approvalsHarness(t, Config{Approvals: true})
			store.set(t, Approvals{Revision: 1, Requests: []ExactApproval{exact, noQuery, tooBig, expired}})
			client := c.client(t, h2)
			send := func(req *http.Request) int {
				t.Helper()
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
				return res.StatusCode
			}
			covert := http.Header{"Authorization": {"Bearer c2VjcmV0"}, "Cookie": {"s=c2VjcmV0"}, "X-Trace": {"c2VjcmV0"}}
			if status := send(newReq("POST", "https://"+host+"/v1/send?ref=main", body, covert)); status != 200 {
				t.Fatalf("approved request: %d", status)
			}
			got := c.log.last()
			for name := range got.Header {
				switch name {
				case "Content-Type", "User-Agent", "Accept-Encoding", "Content-Length":
				default:
					t.Errorf("forwarded header %s outside the approval", name)
				}
			}
			if got.Method != "POST" || got.URL.RawQuery != "ref=main" {
				t.Errorf("forwarded %s ?%s", got.Method, got.URL.RawQuery)
			}
			if status := send(newReq("GET", "https://"+host+"/status", nil, nil)); status != 200 {
				t.Errorf("approved request without query: %d", status)
			}
			seen := len(c.log.paths())
			for name, req := range map[string]*http.Request{
				"query reordered":      newReq("POST", "https://"+host+"/v1/send?ref=main&x=1", body, nil),
				"query added":          newReq("GET", "https://"+host+"/status?x", nil, nil),
				"empty query":          newReq("GET", "https://"+host+"/status?", nil, nil),
				"query encoded":        newReq("POST", "https://"+host+"/v1/send?ref=mai%6E", body, nil),
				"body changed":         newReq("POST", "https://"+host+"/v1/send?ref=main", []byte(`{"event":"build","ok":false}`), nil),
				"header changed":       newReq("POST", "https://"+host+"/v1/send?ref=main", body, http.Header{"User-Agent": {"builder/1.0 c2VjcmV0"}}),
				"header added":         newReq("POST", "https://"+host+"/v1/send?ref=main", body, http.Header{"Accept-Language": {"c2VjcmV0"}}),
				"other method":         newReq("PUT", "https://"+host+"/v1/send?ref=main", body, nil),
				"other path":           newReq("POST", "https://"+host+"/v1/send/", body, nil),
				"body over the limit":  newReq("POST", "https://"+host+"/v1/upload", big, nil),
				"expired":              newReq("GET", "https://"+host+"/old", nil, nil),
				"approved on one host": newReq("GET", "https://www."+host+"/status", nil, nil),
			} {
				res, err := client.Do(req)
				if err != nil {
					if name == "approved on one host" {
						continue // refused at CONNECT
					}
					t.Fatalf("%s: %v", name, err)
				}
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
				if res.StatusCode != 403 {
					t.Errorf("%s: %d, want 403", name, res.StatusCode)
				}
			}
			if n := len(c.log.paths()); n != seen {
				t.Fatalf("upstream saw %d refused requests", n-seen)
			}
		})
	}
}

func TestParseApprovals(t *testing.T) {
	good := approvalGrant(t, egressrules.Grant{Kind: egressrules.KindDomain, Host: "docs.example.org", Methods: []string{"GET"}})
	req, _ := http.NewRequest("GET", "https://docs.example.org/x", nil)
	exact := ExactRequest("docs.example.org", req, nil)
	encode := func(doc any) []byte { raw, _ := json.Marshal(doc); return raw }
	if a, err := ParseApprovals(encode(Approvals{Revision: 3, Rules: []egressrules.Grant{good}, Requests: []ExactApproval{exact}})); err != nil || len(a.Rules) != 1 || len(a.Requests) != 1 {
		t.Fatalf("valid document: %v", err)
	}
	if a, err := ParseApprovals(nil); err != nil || len(a.Rules)+len(a.Requests) != 0 {
		t.Fatalf("empty document: %v", err)
	}
	tamperedGrant := good
	tamperedGrant.Host = "other.example.org"
	tamperedExact := exact
	tamperedExact.Path = "/y"
	badPath := exact
	badPath.Path = "/a/../b"
	badPath.ID = badPath.scopeID()
	badDigest := exact
	badDigest.Body = strings.ToUpper(badDigest.Body)
	badDigest.ID = badDigest.scopeID()
	many := make([]ExactApproval, maxExactApprovals+1)
	for i := range many {
		many[i] = exact
	}
	for name, raw := range map[string][]byte{
		"GitHub rule":     encode(Approvals{Rules: []egressrules.Grant{approvalGrant(t, egressrules.Grant{Kind: egressrules.KindGitHubRepo, Owner: "octo", Repo: "demo"})}}),
		"pass-through":    encode(Approvals{Rules: []egressrules.Grant{approvalGrant(t, egressrules.Grant{Kind: egressrules.KindDomain, Host: "docs.example.org", AnyMethod: true, Passthrough: true})}}),
		"tampered rule":   encode(Approvals{Rules: []egressrules.Grant{tamperedGrant}}),
		"tampered exact":  encode(Approvals{Requests: []ExactApproval{tamperedExact}}),
		"dot segment":     encode(Approvals{Requests: []ExactApproval{badPath}}),
		"digest":          encode(Approvals{Requests: []ExactApproval{badDigest}}),
		"too many":        encode(Approvals{Requests: many}),
		"unknown field":   []byte(`{"revision":1,"open":true}`),
		"trailing data":   []byte(`{"revision":1}{"revision":2}`),
		"trailing brace":  []byte(`{"revision":1}}`),
		"not JSON":        []byte("rules: all"),
		"negative":        []byte(`{"revision":-1}`),
		"oversized":       append([]byte(`{"revision":1,"rules":[]}`), bytes.Repeat([]byte(" "), maxApprovalsBytes)...),
		"method override": encode(Approvals{Requests: []ExactApproval{func() ExactApproval { e := exact; e.Method = "WEBSOCKET"; e.ID = e.scopeID(); return e }()}}),
	} {
		if _, err := ParseApprovals(raw); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// An unreadable or invalid document admits nothing.
func TestApprovalsInvalidDocumentAdmitsNothing(t *testing.T) {
	c, store := approvalsHarness(t, Config{Approvals: true})
	store.set(t, Approvals{Revision: 1, Rules: []egressrules.Grant{approvalGrant(t, egressrules.Grant{Kind: egressrules.KindDomain, Host: "docs.example.org", Methods: []string{"GET"}})}})
	if !c.proxy.approvedHost("docs.example.org") {
		t.Fatal("valid document")
	}
	store.mu.Lock()
	store.raw = append(store.raw, '}')
	store.mu.Unlock()
	if c.proxy.approvedHost("docs.example.org") || c.proxy.ruleApproved("docs.example.org", "GET", "/") {
		t.Fatal("invalid document admits")
	}
	c.proxy.Approvals = func() ([]byte, error) { return nil, io.ErrUnexpectedEOF }
	if c.proxy.approvedHost("docs.example.org") {
		t.Fatal("unreadable document admits")
	}
}

// With approvals on, the document must be there from the start, and losing
// or breaking it later quarantines the proxy (runtime guard).
func TestRuntimeHealthApprovalsRequiredWhenEnabled(t *testing.T) {
	h, _, _, _ := healthFixture(t)
	h.requireConfiguredInputs(Config{Approvals: true})
	if h.check() {
		t.Fatal("missing approvals document accepted")
	}
	if h.reason != "credential-input-unavailable" {
		t.Fatal("reason", h.reason)
	}
}

// The network policy lists only names an approval may reach: exact hosts,
// rule hosts, and a wildcard as one label below its base. Protected hosts,
// a wildcard over one, and expired entries are left out.
func TestApprovalNetworkHosts(t *testing.T) {
	c := Config{
		Approvals:    true,
		PrivateHosts: []string{"intranet.corp.example"},
		Platform:     PlatformFloors{DenyAlways: []string{"*.floor.example.com"}},
	}
	past := time.Now().Add(-time.Hour).Unix()
	a := &Approvals{
		Rules: []egressrules.Grant{
			{Kind: egressrules.KindDomain, Host: "docs.example.org", Methods: []string{"GET"}},
			{Kind: egressrules.KindPath, Host: "pkg.example.net", Path: "/v1/**", Methods: []string{"GET"}},
			{Kind: egressrules.KindWildcard, Host: "*.cdn.example.io", Apex: true, AnyMethod: true},
			{Kind: egressrules.KindWildcard, Host: "*.example.com", AnyMethod: true},
			{Kind: egressrules.KindWildcard, Host: "*.corp.example", AnyMethod: true},
			{Kind: egressrules.KindDomain, Host: "api.anthropic.com", Methods: []string{"GET"}},
			{Kind: egressrules.KindDomain, Host: "old.example.org", Methods: []string{"GET"}, Expires: past},
		},
		Requests: []ExactApproval{
			{Host: "files.example.org"},
			{Host: "github.com"},
			{Host: "gone.example.org", Expires: past},
		},
	}
	got := ApprovalNetworkHosts(c, a)
	want := []string{"*.cdn.example.io", "cdn.example.io", "docs.example.org", "files.example.org", "pkg.example.net"}
	if !slices.Equal(got, want) {
		t.Fatalf("hosts = %v, want %v", got, want)
	}
	if ApprovalNetworkHosts(c, nil) != nil {
		t.Fatal("nil approvals listed hosts")
	}
}

func TestWildcardApprovalAllowed(t *testing.T) {
	c := Config{Platform: PlatformFloors{DenyAlways: []string{"*.floor.example.com"}}}
	for base, want := range map[string]bool{
		"cdn.example.io":    true,
		"example.com":       false, // floor.example.com lies below
		"floor.example.com": false,
		"anthropic.com":     false, // api.anthropic.com lies below
		"github.com":        false,
		"cursor.sh":         false,
	} {
		if got := WildcardApprovalAllowed(c, base); got != want {
			t.Errorf("WildcardApprovalAllowed(%q) = %v, want %v", base, got, want)
		}
	}
}
