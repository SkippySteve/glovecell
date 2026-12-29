package egressrules

import (
	"errors"
	"maps"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// publicSuffix uses the Public Suffix List compiled into golang.org/x/net,
// including its private section (github.io, vercel.app, herokuapp.com, …),
// where anyone can get a subdomain.
func publicSuffix(host string) (string, bool) { return publicsuffix.PublicSuffix(host) }

// sharedPlatforms are domains where third parties can publish under a
// subdomain but which the Public Suffix List does not name as a suffix
// itself (it lists their tenant zones, such as s3.amazonaws.com, instead).
// A wildcard may not overlap them in either direction. Keep this list short:
// it only covers what the list misses (tests check the rest is covered).
var sharedPlatforms = []string{
	// Cloud storage, functions and CDNs with customer subdomains.
	"amazonaws.com", "on.aws", "googleusercontent.com", "run.app", "windows.net",
	"digitaloceanspaces.com", "backblazeb2.com", "fastly.net",
	// Free hosting and blogs.
	"glitch.me", "surge.sh", "wordpress.com", "tumblr.com", "squarespace.com",
	// Tunnels and wildcard DNS that name any address.
	"loca.lt", "localtunnel.me", "serveo.net", "localhost.run", "lhr.life", "pinggy.io", "pinggy.link",
	"nip.io", "sslip.io", "xip.io",
}

// WildcardAllowed reports whether "*.base" may be approved. It refuses public
// suffixes (com, co.uk) and shared hosting platforms (github.io, vercel.app,
// pages.dev, amazonaws.com, any ngrok domain, …), where a wildcard would let
// the agent reach sites anyone can create.
func WildcardAllowed(base string) error {
	if ps, icann := publicSuffix(base); ps == base || !strings.Contains(base, ".") {
		if icann || !strings.Contains(base, ".") {
			return errors.New("*." + base + " covers a public suffix: anyone can register names under it")
		}
		return errors.New("*." + base + " covers a shared hosting platform: anyone can get a subdomain there")
	}
	if err := ValidHost(base); err != nil {
		return err
	}
	for _, label := range strings.Split(base, ".") {
		if strings.HasPrefix(label, "ngrok") {
			return errors.New("*." + base + " covers a tunnelling service: anyone can get a subdomain there")
		}
	}
	for _, d := range sharedPlatforms {
		if base == d || strings.HasSuffix(base, "."+d) || strings.HasSuffix(d, "."+base) {
			return errors.New("*." + base + " covers a shared hosting platform (" + d + "): anyone can get a subdomain there")
		}
	}
	return nil
}

// SharedHost reports whether an exact host is itself on the Public Suffix List
// or a shared platform above, such as s3.amazonaws.com or github.io: content
// there comes from many unrelated owners.
func SharedHost(host string) bool {
	if ps, _ := publicSuffix(host); ps == host {
		return true
	}
	for _, d := range sharedPlatforms {
		if host == d {
			return true
		}
	}
	return false
}

// OnSharedPlatform reports whether a host is, or lives under, a shared hosting
// platform: a private-section Public Suffix List entry (foo.github.io,
// app.vercel.app) or the extra list (x.amazonaws.com). Such hosts share
// addresses and front ends with other tenants, so they never pass through
// without inspection: the proxy could not tell which tenant the client reaches.
func OnSharedPlatform(host string) bool {
	if _, icann := publicSuffix(host); !icann {
		return true
	}
	for _, d := range sharedPlatforms {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// ParentWildcard suggests "*.<registrable domain>" for a subdomain host, such as
// *.example.com for api.eu.example.com. It returns "" with the reason when
// the host is already the registrable domain or the wildcard is refused.
func ParentWildcard(host string) (string, string) {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ValidHost(host) != nil {
		return "", "not a public host name"
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return "", "this host is a public suffix"
	}
	if site == host {
		return "", host + " has no parent domain to widen to; allow the whole domain instead"
	}
	if err := WildcardAllowed(site); err != nil {
		return "", err.Error()
	}
	return "*." + site, ""
}

// PackageHosts are the package registries where packages are approved one at
// a time, by ecosystem. A web rule may
// not cover them in a workspace that requires package approvals.
var PackageHosts = map[string]string{"registry.npmjs.org": "npm", "proxy.golang.org": "go", "sum.golang.org": "go", "pypi.org": "python", "files.pythonhosted.org": "python", "index.crates.io": "rust", "static.crates.io": "rust"}

// DocsDomain decides how a documentation domain is allowed: as *.domain plus
// the domain itself when its owner controls every name below it, or as the
// exact host when it lives on shared hosting (a Public Suffix List private
// entry such as readthedocs.io or github.io, or the extra list above), where
// other tenants publish next to it. reason says why a domain stays exact.
// reference_sources.py decide uses it (cmd/reference-guard), and the
// reference sources test checks every recorded choice against it.
func DocsDomain(domain string) (wildcard bool, reason string) {
	domain = strings.TrimSuffix(strings.ToLower(domain), ".")
	if err := ValidHost(domain); err != nil {
		return false, err.Error()
	}
	if OnSharedPlatform(domain) {
		ps, _ := publicSuffix(domain)
		if ps == domain || !strings.Contains(ps, ".") {
			ps = domain
		}
		for _, d := range sharedPlatforms {
			if domain == d || strings.HasSuffix(domain, "."+d) {
				ps = d
			}
		}
		return false, "shared hosting (" + ps + ")"
	}
	if err := WildcardAllowed(domain); err != nil {
		return false, err.Error()
	}
	for _, host := range slices.Sorted(maps.Keys(PackageHosts)) {
		if strings.HasSuffix(host, "."+domain) {
			return false, "covers the package registry " + host + ", which is approved per package"
		}
	}
	return true, ""
}
