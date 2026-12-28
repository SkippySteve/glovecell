package egressrules

import (
	"slices"
	"strings"
	"testing"
)

func TestPassthroughGuardrails(t *testing.T) {
	g := grant(t, Grant{Kind: KindDomain, Host: "agentn.example.com", AnyMethod: true, Passthrough: true})
	plain := grant(t, Grant{Kind: KindDomain, Host: "agentn.example.com", AnyMethod: true})
	if g.ID == plain.ID || !NeedsConfirm(g) || !Broad(g) || !strings.Contains(Describe(g), "uninspected") || !slices.Contains(Risks(g), PassthroughRisk) {
		t.Fatal("pass-through must be its own, confirmed, visible scope", Describe(g))
	}
	if _, ok := MatchPassthrough([]Grant{g}, "agentn.example.com", 443, now); !ok {
		t.Fatal("pass-through host")
	}
	for _, c := range []struct {
		host string
		port int
	}{{"agentn.example.com", 8443}, {"other.example.com", 443}, {"x.agentn.example.com", 443}} {
		if _, ok := MatchPassthrough([]Grant{g}, c.host, c.port, now); ok {
			t.Error("passed through", c)
		}
	}
	if _, ok := MatchPassthrough([]Grant{plain}, "agentn.example.com", 443, now); ok {
		t.Fatal("an inspected rule passed through")
	}
	expired := g
	expired.Expires = now.Unix() - 1
	expired.ID = grantID(expired)
	if _, ok := MatchPassthrough([]Grant{expired}, "agentn.example.com", 443, now); ok {
		t.Fatal("expired pass-through")
	}
	wild := grant(t, Grant{Kind: KindWildcard, Host: "*.example.com", AnyMethod: true, Passthrough: true})
	if _, ok := MatchPassthrough([]Grant{wild}, "a.b.example.com", 443, now); !ok {
		t.Fatal("wildcard pass-through")
	}
	for _, bad := range []Grant{
		{Kind: KindDomain, Host: "agentn.example.com", Methods: []string{"GET"}, Passthrough: true},
		{Kind: KindPath, Host: "agentn.example.com", Path: "/**", AnyMethod: true, Passthrough: true},
		{Kind: KindGitHubRepo, Owner: "a", Repo: "b", Passthrough: true},
		{Kind: KindDomain, Host: "s3.amazonaws.com", AnyMethod: true, Passthrough: true},
		{Kind: KindDomain, Host: "foo.github.io", AnyMethod: true, Passthrough: true},
		{Kind: KindWildcard, Host: "*.vercel.app", AnyMethod: true, Passthrough: true},
		{Kind: KindWildcard, Host: "*.com", AnyMethod: true, Passthrough: true},
	} {
		if _, err := Normalize(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
