package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
)

func TestProjectWildcardHosts(t *testing.T) {
	c := Config{Rules: []api.HTTPSRule{{Host: "*.2026.example.com", Methods: []string{"GET", "POST"}, Paths: []string{"/"}}}}
	if err := Validate(c); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"portal.2026.example.com", "hhz.2026.example.com"} {
		if !Allowed(c, host, "GET", "/index.html") {
			t.Error("denied", host)
		}
	}
	// Exactly one label: not the base, not deeper names, not lookalikes.
	for _, host := range []string{"2026.example.com", "a.b.2026.example.com", "portal.2026.example.com.evil.test", "portal2026.example.com", "example.com"} {
		if Allowed(c, host, "GET", "/") {
			t.Error("allowed", host)
		}
	}
	if Allowed(c, "portal.2026.example.com", "DELETE", "/") {
		t.Error("method outside the rule allowed")
	}
}

func TestProjectWildcardPaths(t *testing.T) {
	rule := func(paths ...string) Config {
		return Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: paths}}}
	}
	for _, tc := range []struct {
		rule  string
		allow []string
		deny  []string
	}{
		{"/*", []string{"/", "/a", "/a/b/c"}, nil},
		{"/repos/*/issues", []string{"/repos/a/issues", "/repos/a/issues/1"}, []string{"/repos/a/b/issues", "/repos/a/issuesx", "/repos/issues", "/repos/a", "/other/a/issues"}},
		{"/v*/items", []string{"/v1/items", "/v/items", "/v22/items/x"}, []string{"/x1/items", "/v1/x/items"}},
		{"/a/*.js", []string{"/a/main.js", "/a/.js"}, []string{"/a/main.css", "/a/b/main.js"}},
		{"/a/*x*y", []string{"/a/xy", "/a/1x2y", "/a/xyxy"}, []string{"/a/yx", "/a/x"}},
		{"/a/*/", []string{"/a/b/", "/a/b/c"}, []string{"/a/b", "/a"}},
	} {
		c := rule(tc.rule)
		if err := Validate(c); err != nil {
			t.Fatal(tc.rule, err)
		}
		for _, path := range tc.allow {
			if !Allowed(c, "api.example.com", "GET", path) {
				t.Error(tc.rule, "denied", path)
			}
		}
		for _, path := range tc.deny {
			if Allowed(c, "api.example.com", "GET", path) {
				t.Error(tc.rule, "allowed", path)
			}
		}
	}
	// Traversal and doubled slashes are refused before any rule matches.
	c := rule("/*")
	for _, path := range []string{"/a/../b", "/./a", "//a", "/a\\b"} {
		if Allowed(c, "api.example.com", "GET", path) {
			t.Error("allowed", path)
		}
	}
	for _, p := range []string{"/**", "/a/**/b", "*", "/a%2f*", "/a?*", "/a/../*", "//*", "/a#*"} {
		if Validate(rule(p)) == nil {
			t.Error("accepted", p)
		}
	}
}

// Literal paths keep their exact boundaries.
func TestLiteralPathsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		rule, path string
		want       bool
	}{
		{"/api", "/api", true}, {"/api", "/api/x", true}, {"/api", "/apix", false},
		{"/api/", "/api/", true}, {"/api/", "/api/x", true}, {"/api/", "/api", false},
		{"/", "/anything/at/all", true},
	} {
		if got := pathMatches(tc.rule, tc.path); got != tc.want {
			t.Error(tc.rule, tc.path, got)
		}
	}
}

func TestProtectedHostConflict(t *testing.T) {
	protected := []string{"git.example.org", "api.anthropic.com"}
	for _, host := range []string{"*.example.org", "*.anthropic.com"} {
		err := ProtectedHostConflict([]api.HTTPSRule{{Host: host, Methods: []string{"GET"}, Paths: []string{"/"}}}, protected)
		if err == nil || !strings.Contains(err.Error(), "controller manages") {
			t.Error("accepted", host, err)
		}
	}
	// Exact rules and wildcards elsewhere pass; reference rules are the controller's own.
	for _, rule := range []api.HTTPSRule{
		{Host: "*.other.example.org", Methods: []string{"GET"}, Paths: []string{"/"}},
		{Host: "*.example.net", Methods: []string{"GET"}, Paths: []string{"/"}},
		{Host: "docs.example.org", Methods: []string{"GET"}, Paths: []string{"/"}},
		{Host: "*.example.org", Methods: []string{"GET"}, Paths: []string{"/"}, Source: "git:x#a"},
	} {
		if err := ProtectedHostConflict([]api.HTTPSRule{rule}, protected); err != nil {
			t.Error(rule, err)
		}
	}
	for _, host := range []string{"api.anthropic.com", "chatgpt.com", "api.meta.ai", "api2.cursor.sh"} {
		if !strings.Contains(strings.Join(ManagedProviderHosts(), " "), host) {
			t.Error("missing", host)
		}
	}
}

// A wildcard rule never reaches past the platform deny floor: a denied host
// inside the wildcard stays denied on every request, and a wildcard that
// matches a denied wildcard is refused outright.
func TestProjectWildcardRespectsDenyFloor(t *testing.T) {
	floors := PlatformFloors{DenyAlways: []string{"metadata.example.com", "*.blocked.example.com"}}
	rules := []api.HTTPSRule{{Host: "*.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}
	c := Config{Rules: rules, Platform: floors}
	if err := Validate(c); err != nil {
		t.Fatal(err)
	}
	if Allowed(c, "metadata.example.com", "GET", "/") {
		t.Fatal("denied host allowed")
	}
	if !Allowed(c, "docs.example.com", "GET", "/") {
		t.Fatal("other host denied")
	}
	if ProjectRulesConflictWithDeny(floors, []api.HTTPSRule{{Host: "*.blocked.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}) == nil {
		t.Fatal("wildcard equal to a denied wildcard accepted")
	}
}

// "..;x" is ".." to upstreams that drop path parameters first.
func TestDotSegmentsWithParametersRefused(t *testing.T) {
	c := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/repos/*/issues", "/docs"}}}}
	for _, path := range []string{"/repos/a/issues/..;/../admin", "/docs/..;x/admin", "/docs/.;/admin", "/repos/..;/issues"} {
		if Allowed(c, "api.example.com", "GET", path) {
			t.Error("allowed", path)
		}
	}
	if !Allowed(c, "api.example.com", "GET", "/docs/a;b") {
		t.Error("ordinary parameter denied")
	}
}

// A wildcard admits unlimited names; the leaf cache stays bounded.
func TestCertificateCacheBounded(t *testing.T) {
	cert, key, err := GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Rules: []api.HTTPSRule{{Host: "*.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}}, cert, key)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3*maxCachedCerts; i++ {
		if _, err := s.certificate(fmt.Sprintf("h%d.example.com", i)); err != nil {
			t.Fatal(err)
		}
		if len(s.certs) > maxCachedCerts {
			t.Fatal("cache grew to", len(s.certs))
		}
	}
	if _, ok := s.certs[fmt.Sprintf("h%d.example.com", 3*maxCachedCerts-1)]; !ok {
		t.Fatal("newest certificate not cached")
	}
}

// An exact denied host named like the old synthetic probe no longer blocks
// the whole wildcard; it stays denied on its own.
func TestDeniedProbeHostInsideWildcard(t *testing.T) {
	floors := PlatformFloors{DenyAlways: []string{"probe.example.com"}}
	rules := []api.HTTPSRule{{Host: "*.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}
	if err := ProjectRulesConflictWithDeny(floors, rules); err != nil {
		t.Fatal(err)
	}
	c := Config{Rules: rules, Platform: floors}
	if Allowed(c, "probe.example.com", "GET", "/") || !Allowed(c, "docs.example.com", "GET", "/") {
		t.Fatal("deny floor inside wildcard wrong")
	}
}

// End to end through the proxy: CONNECT and inspected requests apply the
// wildcard host and path rules, not only Allowed.
func TestWildcardRulesThroughProxy(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("allowed")) }))
	defer upstream.Close()
	cert, key, err := GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{Rules: []api.HTTPSRule{{Host: "*.example.com", Methods: []string{"GET"}, Paths: []string{"/repos/*/issues"}}}}, cert, key)
	if err != nil {
		t.Fatal(err)
	}
	upstreamURL, _ := url.Parse(upstream.URL)
	roots := x509.NewCertPool()
	roots.AddCert(upstream.Certificate())
	p.Transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	p.Transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstreamURL.Host)
	}
	server := httptest.NewServer(p)
	defer server.Close()
	serverURL, _ := url.Parse(server.URL)
	ca := x509.NewCertPool()
	ca.AppendCertsFromPEM(cert)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(serverURL), TLSClientConfig: &tls.Config{RootCAs: ca}}}
	for _, tc := range []struct {
		method, url string
		status      int
	}{
		{"GET", "https://a.example.com/repos/x/issues", 200},
		{"GET", "https://b.example.com/repos/x/issues/7", 200},
		{"GET", "https://a.example.com/repos/x/y/issues", 403},
		{"GET", "https://a.example.com/repos/..;/issues", 403},
		{"GET", "https://a.example.com/other", 403},
		{"POST", "https://a.example.com/repos/x/issues", 403},
	} {
		req, _ := http.NewRequest(tc.method, tc.url, nil)
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != tc.status {
			t.Errorf("%s %s: got %d want %d", tc.method, tc.url, res.StatusCode, tc.status)
		}
	}
	// The base, deeper names and lookalikes never get a tunnel.
	for _, u := range []string{"https://example.com/repos/x/issues", "https://a.b.example.com/repos/x/issues", "https://a.example.com.evil.test/repos/x/issues"} {
		if res, err := client.Get(u); err == nil {
			res.Body.Close()
			t.Error("tunnel opened", u)
		}
	}
}
