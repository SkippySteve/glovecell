package proxy

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
)

// Project HTTPS rules may use two kinds of wildcard:
//
//   - Host "*.example.com": exactly one label below example.com, the same
//     match as reference rules and Cilium's toFQDNs matchPattern. The base
//     must sit below a public suffix ("*.com" and "*.co.uk" are refused) and
//     the wildcard must not cover a host the controller manages
//     (ProtectedHostConflict).
//   - "*" in a path: any run of characters inside one path segment, never a
//     "/". Paths stay prefixes, so "/*" allows the whole host and
//     "/repos/*/issues" allows "/repos/a/issues/1" but not "/repos/a/b/issues".

func validateRuleHost(host string) error {
	base, wildcard := strings.CutPrefix(host, "*.")
	if len(host) > 253 || !dnsHost.MatchString(base) || net.ParseIP(base) != nil {
		return errors.New("HTTPS rules require lowercase DNS hosts, optionally *.domain")
	}
	if wildcard && !WildcardAllowed(base) {
		return fmt.Errorf("HTTPS rule host %q: a wildcard needs a domain below a public suffix", host)
	}
	if wildcard && addressInNameZone(base) {
		return fmt.Errorf("HTTPS rule host %q: names under %s encode an IP address, so the wildcard would reach any public server; name the hosts exactly", host, base)
	}
	return nil
}

// addressInNameZones answer any label with the IP address it spells
// ("1-2-3-4.nip.io"), so a wildcard below them is an address range, not a
// set of names. The Public Suffix List does not list them.
var addressInNameZones = []string{"nip.io", "sslip.io", "xip.io", "traefik.me", "localtest.me", "lvh.me", "nip.direct"}

func addressInNameZone(base string) bool {
	for _, zone := range addressInNameZones {
		if base == zone || strings.HasSuffix(base, "."+zone) {
			return true
		}
	}
	return false
}

func validateRulePath(p string) error {
	if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "%?\\#") || strings.Contains(p, "..") || strings.Contains(p, "//") {
		return fmt.Errorf("invalid HTTPS path prefix %q", p)
	}
	if strings.Contains(p, "**") {
		return fmt.Errorf("invalid HTTPS path prefix %q: * matches within one segment; ** is not supported", p)
	}
	return nil
}

// pathMatches reports whether a request path falls under a rule path. A
// literal rule path is a prefix that ends at a segment boundary; a "*" in a
// rule path matches any characters within one segment.
func pathMatches(rule, path string) bool {
	if !strings.Contains(rule, "*") {
		return path == rule || rule == "/" || strings.HasPrefix(path, strings.TrimSuffix(rule, "/")+"/")
	}
	want := strings.Split(rule, "/")
	trailing := want[len(want)-1] == ""
	if trailing {
		want = want[:len(want)-1]
	}
	got := strings.Split(path, "/")
	if len(got) < len(want) {
		return false
	}
	for i := range want {
		if !segmentMatches(want[i], got[i]) {
			return false
		}
	}
	// A rule ending in "/" needs something below it, as a literal one does.
	return len(got) > len(want) || !trailing
}

// segmentMatches matches one path segment against a pattern whose only
// metacharacter is "*" (any run of characters, including none).
func segmentMatches(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	first, last := parts[0], parts[len(parts)-1]
	if len(s) < len(first)+len(last) || !strings.HasPrefix(s, first) || !strings.HasSuffix(s, last) {
		return false
	}
	s = s[len(first) : len(s)-len(last)]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return true
}

// ProtectedHostConflict refuses a project rule whose wildcard host covers a
// protected host: one whose requests must keep their own checks (Git hosts,
// private hosts, brokered and GitHub broker hosts, the reader route). An exact
// rule for such a host is refused by the callers' existing checks.
func ProtectedHostConflict(rules []api.HTTPSRule, protected []string) error {
	for _, rule := range rules {
		if rule.Source != "" {
			continue
		}
		websocket := slices.Contains(rule.Methods, WebSocketMethod)
		for _, host := range protected {
			if !hostMatches(rule.Host, strings.ToLower(host)) {
				continue
			}
			// The proxy refuses plain HTTP there at runtime; say so at save time.
			if rule.PlainHTTP {
				return fmt.Errorf("HTTPS rule host %q: plain HTTP is not available on %s, which the controller manages", rule.Host, host)
			}
			// The proxy refuses WebSockets there at runtime; say so at save time.
			if websocket {
				return fmt.Errorf("HTTPS rule host %q: WEBSOCKET is not available on %s, which the controller manages", rule.Host, host)
			}
			if strings.HasPrefix(rule.Host, "*.") {
				return fmt.Errorf("HTTPS rule host %q covers %s, which the controller manages; name the other hosts exactly", rule.Host, host)
			}
		}
	}
	return nil
}

// ManagedProviderHosts lists the hosts brokered and subscription providers
// own. A project wildcard must not cover them.
func ManagedProviderHosts() []string {
	hosts := []string{"api.meta.ai"}
	for _, names := range BrokeredProviders {
		hosts = append(hosts, names...)
	}
	return hosts
}
