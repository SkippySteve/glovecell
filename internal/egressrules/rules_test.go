package egressrules

import (
	"slices"
	"strings"
	"testing"
	"time"
)

var now = time.Unix(1800000000, 0)

func grant(t *testing.T, g Grant) Grant {
	t.Helper()
	out, err := Normalize(g)
	if err != nil {
		t.Fatalf("%+v: %v", g, err)
	}
	return out
}

func allows(grants []Grant, method, url string) bool {
	scheme, rest, _ := strings.Cut(url, "://")
	host, path, _ := strings.Cut(rest, "/")
	port := 443
	if scheme == "http" {
		port = 80
	}
	_, _, ok := Match(grants, Request{Scheme: scheme, Host: host, Method: method, Path: "/" + path, Port: port}, now)
	return ok
}

func TestPathPatterns(t *testing.T) {
	cases := []struct {
		pattern string
		yes     []string
		no      []string
	}{
		{"/v1/*/models", []string{"/v1/gpt/models", "/v1/gpt/models/", "//v1//gpt/models"}, []string{"/v1/models", "/v1/a/b/models", "/v1/gpt/models/x", "/v2/gpt/models"}},
		{"/repos/**", []string{"/repos", "/repos/", "/repos/a", "/repos/a/b/c"}, []string{"/", "/repository", "/other/repos/a"}},
		{"/a/**/z", []string{"/a/z", "/a/b/z", "/a/b/c/z"}, []string{"/a/b", "/z"}},
		{"/files/*.tgz", []string{"/files/x-1.0.tgz", "/files/x-1.0.tgz/sig"}, []string{"/files/x.zip", "/files/a/x.tgz", "/files/x.zip/a.tgz"}},
		// A "*" in the last segment covers everything below it, not the parent itself.
		{"/v2/wazuh/*", []string{"/v2/wazuh/wazuh-indexer", "/v2/wazuh/wazuh-indexer/manifests/5.0.0", "/v2/wazuh/a/blobs/sha256:00"}, []string{"/v2/wazuh", "/v2/wazuh/", "/v2/other/a", "/v2/wazuhx/a"}},
		{"/v2/wazuh/*/manifests/*", []string{"/v2/wazuh/m/manifests/5.0.0", "/v2/wazuh/m/manifests/5.0.0/x"}, []string{"/v2/wazuh/m/manifests", "/v2/wazuh/m/blobs/x"}},
		{"/exact/path", []string{"/exact/path", "/exact/path/"}, []string{"/exact", "/exact/path/more", "/Exact/path"}},
		{"/", []string{"/", ""}, []string{"/a"}},
	}
	for _, c := range cases {
		p, err := CanonicalPattern(c.pattern)
		if err != nil {
			t.Fatal(c.pattern, err)
		}
		for _, path := range c.yes {
			segs, err := NormalizePath(path)
			if err != nil || !MatchPath(p, segs, false) {
				t.Errorf("%s should match %q (%v)", c.pattern, path, err)
			}
		}
		for _, path := range c.no {
			segs, err := NormalizePath(path)
			if err == nil && MatchPath(p, segs, false) {
				t.Errorf("%s should not match %q", c.pattern, path)
			}
		}
	}
}

func TestPatternSyntax(t *testing.T) {
	for _, bad := range []string{"", "v1/x", "/a/../b", "/a/./b", "/a/..;x/b", "/a%2Fb", `/a\b`, "/a?b", "/a#b", "/a/[b]", "/a/{b,c}", "/a**", "/a/**x", "/a b", "/a/\x00", "/" + strings.Repeat("a/", 40), "/**/**/**/**/**"} {
		if _, err := CanonicalPattern(bad); err == nil {
			t.Errorf("pattern %q accepted", bad)
		}
	}
	for in, want := range map[string]string{"/a//b/": "/a/b", "/": "/", "//": "/", " /repos/** ": "/repos/**"} {
		if got, err := CanonicalPattern(in); err != nil || got != want {
			t.Errorf("%q: got %q %v", in, got, err)
		}
	}
}

// Normalization happens before matching, so traversal, doubled slashes and
// encodings cannot move a request out of the rule that names its directory.
func TestNormalizationCannotEscapeARule(t *testing.T) {
	g := []Grant{grant(t, Grant{Kind: KindPath, Host: "api.example.com", Path: "/a/**", Methods: []string{"GET"}})}
	for _, path := range []string{"a/x", "a//x", "a/./x", "a/b/../x", "a/%78", "a"} {
		if !allows(g, "GET", "https://api.example.com/"+path) {
			t.Errorf("/%s should be allowed", path)
		}
	}
	for _, path := range []string{
		"a/../b", "a/../../b", "a/%2e%2e/b", "a/%2E%2E/b", "a/.%2e/b", "a/..%2fb", "a/x/..%2F..%2Fb",
		"a/%252e%252e/b", "a/..;/b", "a/..;jsessionid=1/b", "a/%2e%2e;x/b", `a\..\b`, "a/%5c..%5cb",
		"a/x%00", "a/%0d%0a", "b/../a/../b", "../a", "a/%zz", "%2e%2e/a",
	} {
		if allows(g, "GET", "https://api.example.com/"+path) {
			t.Errorf("/%s escaped /a/**", path)
		}
	}
	// An encoded slash may be one segment or two to the server, so only ** matches it.
	one := []Grant{grant(t, Grant{Kind: KindPath, Host: "api.example.com", Path: "/a/*/c", Methods: []string{"GET"}})}
	if allows(one, "GET", "https://api.example.com/a/x%2Fy/c") || allows(one, "GET", "https://api.example.com/a%2Fb/c") || allows(one, "GET", "https://api.example.com/a/100%25/c") {
		t.Fatal("* matched an encoded slash or percent")
	}
	if !allows(one, "GET", "https://api.example.com/a/x%20y/c") {
		t.Fatal("ordinary escapes must still match")
	}
	if !allows(g, "GET", "https://api.example.com/a/x%2Fy") {
		t.Fatal("** should cover an encoded slash below the prefix")
	}
	if segs, err := NormalizePath("/a/b/../c//d/./e"); err != nil || len(segs) != 4 || segs[1].Value != "c" {
		t.Fatal(segs, err)
	}
}

func TestDomainAndMethods(t *testing.T) {
	g := []Grant{grant(t, Grant{Kind: KindDomain, Host: "Docs.Example.com.", Methods: []string{"HEAD", "GET", "GET"}})}
	if g[0].Host != "docs.example.com" || !slices.Equal(g[0].Methods, []string{"GET", "HEAD"}) {
		t.Fatal(g[0])
	}
	if !allows(g, "GET", "https://docs.example.com/any/path") || !allows(g, "HEAD", "http://docs.example.com/") {
		t.Fatal("domain rule did not allow")
	}
	if allows(g, "POST", "https://docs.example.com/x") || allows(g, "GET", "https://api.example.com/x") || allows(g, "GET", "https://evil.docs.example.com/x") || allows(g, "GET", "https://docs.example.com.evil.net/x") {
		t.Fatal("domain rule too broad")
	}
	any := []Grant{grant(t, Grant{Kind: KindDomain, Host: "docs.example.com", AnyMethod: true})}
	if !allows(any, "PROPFIND", "https://docs.example.com/x") || !allows(any, "DELETE", "https://docs.example.com/x") {
		t.Fatal("any method")
	}
	// Non-standard ports need an exact approval.
	if _, _, ok := Match(any, Request{Scheme: "https", Host: "docs.example.com", Method: "GET", Path: "/", Port: 8443}, now); ok {
		t.Fatal("port 8443 matched")
	}
	for _, bad := range []Grant{
		{Kind: KindDomain, Host: "docs.example.com"},
		{Kind: KindDomain, Host: "docs.example.com", Methods: []string{"TRACE"}},
		{Kind: KindDomain, Host: "docs.example.com", Methods: []string{"GET"}, Path: "/x"},
		{Kind: KindDomain, Host: "1.2.3.4", Methods: []string{"GET"}},
		{Kind: KindDomain, Host: "localhost", Methods: []string{"GET"}},
		{Kind: KindDomain, Host: "co.uk", Methods: []string{"GET"}},
		{Kind: KindDomain, Host: "controller.svc", Methods: []string{"GET"}},
		{Kind: KindDomain, Host: "a.cluster.local", Methods: []string{"GET"}},
		{Kind: KindDomain, Host: "*.example.com", Methods: []string{"GET"}},
		{Kind: "everything", Host: "docs.example.com", Methods: []string{"GET"}},
	} {
		if _, err := Normalize(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestExpiry(t *testing.T) {
	g := grant(t, Grant{Kind: KindDomain, Host: "docs.example.com", Methods: []string{"GET"}, Expires: now.Unix() + 60})
	if !allows([]Grant{g}, "GET", "https://docs.example.com/") {
		t.Fatal("active rule")
	}
	g.Expires = now.Unix()
	if allows([]Grant{g}, "GET", "https://docs.example.com/") {
		t.Fatal("expired rule matched")
	}
}

func TestWildcards(t *testing.T) {
	g := grant(t, Grant{Kind: KindWildcard, Host: "*.example.com", Methods: []string{"GET"}})
	for _, host := range []string{"a.example.com", "a.b.c.example.com"} {
		if !allows([]Grant{g}, "GET", "https://"+host+"/x") {
			t.Error(host)
		}
	}
	for _, host := range []string{"example.com", "example.com.evil.net", "badexample.com"} {
		if allows([]Grant{g}, "GET", "https://"+host+"/x") {
			t.Error("matched", host)
		}
	}
	apex := grant(t, Grant{Kind: KindWildcard, Host: "*.example.com", Methods: []string{"GET"}, Apex: true})
	if !allows([]Grant{apex}, "GET", "https://example.com/") || apex.ID == g.ID {
		t.Fatal("apex option")
	}
	// Public suffixes and shared platforms: the maintained list plus the small extra list.
	for _, base := range []string{"com", "co.uk", "github.io", "githubusercontent.com", "amazonaws.com", "s3.amazonaws.com", "us-east-1.amazonaws.com",
		"cloudfront.net", "vercel.app", "pages.dev", "herokuapp.com", "ngrok.io", "ngrok-free.app", "ngrok.app", "ngrok.dev", "workers.dev",
		"netlify.app", "fly.dev", "r2.dev", "trycloudflare.com", "googleapis.com", "googleusercontent.com", "appspot.com", "blob.core.windows.net",
		"windows.net", "azurewebsites.net", "firebaseapp.com", "web.app", "run.app", "on.aws", "nip.io", "sslip.io", "loca.lt", "x.ngrok.pizza", "ngrok-custom.example.com"} {
		if _, err := Normalize(Grant{Kind: KindWildcard, Host: "*." + base, Methods: []string{"GET"}}); err == nil {
			t.Errorf("*.%s accepted", base)
		}
	}
	for _, base := range []string{"example.com", "github.com", "npmjs.org", "example.co.uk", "foo.github.io"} {
		if _, err := Normalize(Grant{Kind: KindWildcard, Host: "*." + base, Methods: []string{"GET"}}); err != nil {
			t.Errorf("*.%s refused: %v", base, err)
		}
	}
	// A wildcard never reaches a tenant zone the list names below its base.
	tenant := grant(t, Grant{Kind: KindWildcard, Host: "*.example.com", AnyMethod: true})
	if !hostMatches(tenant.Host, "a.example.com") {
		t.Fatal("ordinary subdomain")
	}
	if hostMatches("*.github.com", "evil.github.io") {
		t.Fatal("suffix confusion")
	}
}

// The extra list holds only what the Public Suffix List misses.
func TestSharedPlatformsAreNotAlreadyListed(t *testing.T) {
	for _, d := range sharedPlatforms {
		if ps, _ := publicSuffix(d); ps == d {
			t.Errorf("%s is already a public suffix; drop it from sharedPlatforms", d)
		}
	}
}

func TestParentWildcard(t *testing.T) {
	for host, want := range map[string]string{"api.eu.example.com": "*.example.com", "api.github.com": "*.github.com", "example.com": "", "objects.githubusercontent.com": "", "foo.github.io": "", "sts.amazonaws.com": "", "x.ngrok.io": "", "a.b.example.co.uk": "*.example.co.uk"} {
		if got, reason := ParentWildcard(host); got != want || (got == "" && reason == "") {
			t.Errorf("%s: %q %q", host, got, reason)
		}
	}
}

func TestGitHubRepoExpansion(t *testing.T) {
	read := grant(t, Grant{Kind: KindGitHubRepo, Owner: "Steve", Repo: "Tool.git"})
	if read.Repo != "Tool" {
		t.Fatal(read.Repo)
	}
	yes := [][2]string{
		{"GET", "https://github.com/Steve/Tool/info/refs"},
		{"GET", "https://github.com/steve/tool.git/info/refs"},
		{"POST", "https://github.com/Steve/Tool.git/git-upload-pack"},
		{"POST", "https://github.com/Steve/Tool/git-upload-pack"},
		{"GET", "https://github.com/Steve/Tool/releases/download/v1/tool.tgz"},
		{"GET", "https://github.com/Steve/Tool/archive/refs/heads/main.tar.gz"},
		{"GET", "https://api.github.com/repos/Steve/Tool"},
		{"GET", "https://api.github.com/repos/Steve/Tool/releases/latest"},
		{"GET", "https://raw.githubusercontent.com/Steve/Tool/main/README.md"},
		{"GET", "https://codeload.github.com/Steve/Tool/tar.gz/refs/heads/main"},
		{"GET", "https://media.githubusercontent.com/media/Steve/Tool/main/big.bin"},
		{"GET", "https://release-assets.githubusercontent.com/github-production-release-asset/1/2"},
		{"GET", "https://objects.githubusercontent.com/github-production-release-asset-2e65be/1"},
	}
	no := [][2]string{
		{"POST", "https://github.com/Steve/Tool/git-receive-pack"},
		{"POST", "https://github.com/Steve/Tool.git/git-receive-pack"},
		{"POST", "https://api.github.com/repos/Steve/Tool/issues"},
		{"DELETE", "https://api.github.com/repos/Steve/Tool"},
		{"POST", "https://uploads.github.com/repos/Steve/Tool/releases/1/assets"},
		{"GET", "https://github.com/Steve/Other/info/refs"},
		{"POST", "https://github.com/Steve/Other/git-upload-pack"},
		{"GET", "https://api.github.com/repos/Steve/Other"},
		{"GET", "https://api.github.com/repos/Steve/Tool/../Other"},
		{"GET", "https://raw.githubusercontent.com/Steve/Other/main/x"},
		{"GET", "https://raw.githubusercontent.com/Steve/Tool/../Other/main/x"},
		{"GET", "https://github.com/Steve/Tool/settings"},
		{"POST", "https://api.github.com/graphql"},
		{"HEAD", "https://release-assets.githubusercontent.com/x"},
		{"PUT", "https://objects.githubusercontent.com/x"},
		{"GET", "https://gist.githubusercontent.com/Steve/x"},
	}
	for _, c := range yes {
		if !allows([]Grant{read}, c[0], c[1]) {
			t.Errorf("read should allow %s %s", c[0], c[1])
		}
	}
	for _, c := range no {
		if allows([]Grant{read}, c[0], c[1]) {
			t.Errorf("read allowed %s %s", c[0], c[1])
		}
	}
	write := grant(t, Grant{Kind: KindGitHubRepo, Owner: "Steve", Repo: "Tool", Write: true})
	for _, c := range [][2]string{{"POST", "https://github.com/Steve/Tool/git-receive-pack"}, {"POST", "https://github.com/Steve/Tool.git/git-receive-pack"}, {"POST", "https://api.github.com/repos/Steve/Tool/issues"}, {"PATCH", "https://api.github.com/repos/Steve/Tool/pulls/1"}, {"POST", "https://uploads.github.com/repos/Steve/Tool/releases/1/assets"}} {
		if !allows([]Grant{write}, c[0], c[1]) {
			t.Errorf("write should allow %s %s", c[0], c[1])
		}
	}
	for _, c := range [][2]string{{"POST", "https://github.com/Steve/Other/git-receive-pack"}, {"POST", "https://api.github.com/repos/Steve/Other/issues"}, {"PUT", "https://release-assets.githubusercontent.com/x"}} {
		if allows([]Grant{write}, c[0], c[1]) {
			t.Errorf("write allowed %s %s", c[0], c[1])
		}
	}
	if write.ID == read.ID {
		t.Fatal("read and write share an ID")
	}
}

func TestGitHubOwner(t *testing.T) {
	g := grant(t, Grant{Kind: KindGitHubOwner, Owner: "steve"})
	for _, u := range []string{"https://github.com/steve/a/info/refs", "https://github.com/steve/b.git/info/refs", "https://api.github.com/repos/steve/c/pulls", "https://raw.githubusercontent.com/steve/d/main/x"} {
		if !allows([]Grant{g}, "GET", u) {
			t.Error(u)
		}
	}
	for _, u := range []string{"https://github.com/other/a/info/refs", "https://api.github.com/repos/other/c", "https://api.github.com/user"} {
		if allows([]Grant{g}, "GET", u) {
			t.Error("allowed", u)
		}
	}
	if allows([]Grant{g}, "POST", "https://github.com/steve/a/git-receive-pack") {
		t.Fatal("owner read allowed push")
	}
	for _, bad := range []Grant{{Kind: KindGitHubOwner, Owner: "steve", Repo: "x"}, {Kind: KindGitHubRepo, Owner: "steve"}, {Kind: KindGitHubRepo, Owner: "-x", Repo: "y"}, {Kind: KindGitHubRepo, Owner: "x", Repo: ".."}, {Kind: KindGitHubRepo, Owner: "x", Repo: "y", Methods: []string{"GET"}}, {Kind: KindGitHubRepo, Owner: "x", Repo: "a/b"}} {
		if _, err := Normalize(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestGitHubProjectFromRequests(t *testing.T) {
	for _, c := range []struct{ host, path, owner, repo string }{
		{"github.com", "/steve/tool.git/info/refs", "steve", "tool"},
		{"api.github.com", "/repos/steve/tool/releases", "steve", "tool"},
		{"raw.githubusercontent.com", "/steve/tool/main/x", "steve", "tool"},
		{"codeload.github.com", "/steve/tool/zip/main", "steve", "tool"},
		{"media.githubusercontent.com", "/media/steve/tool/main/x", "steve", "tool"},
		{"github.com", "/settings/profile", "", ""},
		{"github.com", "/steve", "", ""},
		{"api.github.com", "/user", "", ""},
		{"example.com", "/steve/tool", "", ""},
	} {
		owner, repo, ok := GitHubProject(c.host, c.path)
		if owner != c.owner || repo != c.repo || ok != (c.owner != "") {
			t.Errorf("%s%s: %q %q %v", c.host, c.path, owner, repo, ok)
		}
	}
}

func TestValidateRejectsTamperedGrants(t *testing.T) {
	g := grant(t, Grant{Kind: KindPath, Host: "api.example.com", Path: "/v1/**", Methods: []string{"GET"}})
	wider := g
	wider.Path = "/**"
	if Validate(wider) == nil {
		t.Fatal("changed scope kept its ID")
	}
	wider = g
	wider.Methods = []string{"GET", "POST"}
	if Validate(wider) == nil {
		t.Fatal("changed methods kept its ID")
	}
	if _, _, ok := Match([]Grant{wider}, Request{Scheme: "https", Host: "api.example.com", Method: "POST", Path: "/v1/x", Port: 443}, now); ok {
		t.Fatal("tampered grant matched")
	}
}

func TestRisksAndSuggestions(t *testing.T) {
	any := grant(t, Grant{Kind: KindDomain, Host: "s3.amazonaws.com", AnyMethod: true})
	text := strings.Join(Risks(any), " ")
	for _, want := range []string{"upload", "many unrelated owners", "Permanent"} {
		if !strings.Contains(text, want) {
			t.Errorf("risk text lacks %q: %s", want, text)
		}
	}
	if !Broad(any) || !NeedsConfirm(any) {
		t.Fatal("any method is broad and needs confirmation")
	}
	write := grant(t, Grant{Kind: KindGitHubRepo, Owner: "steve", Repo: "tool", Write: true})
	if !strings.Contains(strings.Join(Risks(write), " "), "push") || !NeedsConfirm(write) {
		t.Fatal(Risks(write))
	}
	exact := grant(t, Grant{Kind: KindPath, Host: "api.example.com", Path: "/v1/x", Methods: []string{"GET"}})
	if Broad(exact) || NeedsConfirm(exact) || len(Risks(exact)) != 0 {
		t.Fatal("exact GET is narrow", Risks(exact))
	}
	below := grant(t, Grant{Kind: KindPath, Host: "registry-1.docker.io", Path: "/v2/wazuh/*", Methods: []string{"GET"}})
	inner := grant(t, Grant{Kind: KindPath, Host: "api.example.com", Path: "/v1/*/models", Methods: []string{"GET"}})
	if !strings.Contains(strings.Join(Risks(below), " "), "everything below it") || strings.Contains(strings.Join(Risks(inner), " "), "below") {
		t.Fatal(Risks(below), Risks(inner))
	}
	s := Suggest("api.github.com", "GET", "/repos/steve/tool/releases/latest")
	if s.Pattern != "/repos/steve/tool/releases/**" || s.Wildcard != "*.github.com" || s.Owner != "steve" || s.Repo != "tool" {
		t.Fatalf("%+v", s)
	}
	if s := Suggest("objects.githubusercontent.com", "GET", "/x"); s.Wildcard != "" || s.WildcardReason == "" || s.Pattern != "/**" {
		t.Fatalf("%+v", s)
	}
	for _, g := range []Grant{any, write, exact, grant(t, Grant{Kind: KindWildcard, Host: "*.example.com", Methods: []string{"GET"}, Apex: true}), grant(t, Grant{Kind: KindGitHubOwner, Owner: "steve"})} {
		if Describe(g) == "" || Describe(g) == g.Kind {
			t.Error("no description", g)
		}
	}
}

func TestMatchHost(t *testing.T) {
	grants := []Grant{
		grant(t, Grant{Kind: KindPath, Host: "api.example.com", Path: "/v1/**", Methods: []string{"GET"}}),
		grant(t, Grant{Kind: KindWildcard, Host: "*.docs.example.org", Methods: []string{"GET"}, Apex: true}),
		grant(t, Grant{Kind: KindDomain, Host: "old.example.net", Methods: []string{"GET"}, Expires: now.Unix()}),
	}
	for _, host := range []string{"api.example.com", "API.example.com.", "docs.example.org", "a.b.docs.example.org"} {
		if _, ok := MatchHost(grants, host, now); !ok {
			t.Errorf("%s not covered", host)
		}
	}
	for _, host := range []string{"example.com", "x.api.example.com", "docs.example.org.evil.example", "old.example.net", "example.org"} {
		if g, ok := MatchHost(grants, host, now); ok {
			t.Errorf("%s covered by %+v", host, g)
		}
	}
	tampered := grants[0]
	tampered.Host = "other.example.com"
	if _, ok := MatchHost([]Grant{tampered}, "other.example.com", now); ok {
		t.Error("a grant whose ID does not match its scope covered a host")
	}
}
