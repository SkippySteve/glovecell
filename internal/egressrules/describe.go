package egressrules

import (
	"slices"
	"strings"
)

func methodText(g Grant) string {
	if g.AnyMethod {
		return "any method"
	}
	return strings.Join(g.Methods, ", ")
}

// Describe is the grant in one plain line, for the console and audit records.
func Describe(g Grant) string {
	if g.Passthrough {
		g.Passthrough = false
		return Describe(g) + ", passed through uninspected"
	}
	switch g.Kind {
	case KindPath:
		return methodText(g) + " on " + g.Host + g.Path
	case KindDomain:
		return methodText(g) + " on every path of " + g.Host
	case KindWildcard:
		base := strings.TrimPrefix(g.Host, "*.")
		if g.Apex {
			return methodText(g) + " on " + base + " and every subdomain of it"
		}
		return methodText(g) + " on every subdomain of " + base + " (not " + base + " itself)"
	case KindGitHubRepo, KindGitHubOwner:
		target := "GitHub project " + g.Owner + "/" + g.Repo
		if g.Kind == KindGitHubOwner {
			target = "every GitHub repository of " + g.Owner
		}
		if g.Write {
			return target + ", read and write"
		}
		return target + ", read only"
	}
	return g.Kind
}

// Broad grants allow more than one known path with chosen methods: a whole
// domain, a wildcard, any method, every repository of an owner, or GitHub
// write. The console offers them with an expiry and starts at one day.
func Broad(g Grant) bool {
	return g.Kind == KindDomain || g.Kind == KindWildcard || g.AnyMethod || g.Kind == KindGitHubOwner || g.Write || g.Passthrough
}

// NeedsConfirm grants let the agent send or change data, or hide it from
// inspection, so the operator ticks an explicit confirmation: any method,
// GitHub write, or pass-through.
func NeedsConfirm(g Grant) bool { return g.AnyMethod || g.Write || g.Passthrough }

// PassthroughRisk is the one-line note next to the pass-through switch.
const PassthroughRisk = "With inspection off, the console cannot show or limit what is sent to this domain: Activity shows only the domain and the connection, not requests."

// Risks explains, in plain words, what the grant lets an agent do beyond the
// request that prompted it.
func Risks(g Grant) []string {
	out := []string{}
	writes := slices.ContainsFunc(g.Methods, func(m string) bool { return m == "POST" || m == "PUT" || m == "PATCH" || m == "DELETE" })
	switch g.Kind {
	case KindPath:
		if CoversBelow(g.Path) {
			out = append(out, "Every path matching the pattern, and everything below it, is allowed, including ones not seen yet.")
		} else if strings.Contains(g.Path, "*") {
			out = append(out, "Every path matching the pattern is allowed, including ones not seen yet.")
		}
	case KindDomain:
		out = append(out, "Every path on "+g.Host+" is allowed, including ones not seen yet.")
		if SharedHost(g.Host) {
			out = append(out, g.Host+" hosts content from many unrelated owners, so this is not one trusted site.")
		}
	case KindWildcard:
		out = append(out, "Every current and future subdomain is allowed, including ones run by other teams or customers of the same company.")
	case KindGitHubRepo, KindGitHubOwner:
		scope := g.Owner + "/" + g.Repo
		if g.Kind == KindGitHubOwner {
			scope = "every repository of " + g.Owner
			out = append(out, "Covers every repository "+g.Owner+" has now or creates later.")
		}
		out = append(out, "Read lets the agent clone and download "+scope+" and its releases. Release files come from GitHub's shared download hosts, which serve any repository's file to whoever holds a signed link.")
		if g.Write {
			out = append(out, "Write lets the agent push commits to "+scope+" and create or change its issues, pull requests and releases, with whatever GitHub credential it holds.")
		}
	}
	if g.Passthrough {
		out = append(out, PassthroughRisk)
	}
	if g.AnyMethod {
		out = append(out, "Any method lets the agent upload, change or delete data there, not just read it.")
	} else if writes {
		out = append(out, "POST, PUT, PATCH or DELETE let the agent send data there, so it could upload files or secrets.")
	}
	if g.Expires == 0 && Broad(g) {
		out = append(out, "Permanent: the rule stays until you remove it.")
	}
	return out
}

// Suggestion is what the console offers for one blocked request.
type Suggestion struct {
	Host, Method, Path string
	// Pattern is the path one level up with "/**", for "this path prefix".
	Pattern string
	// Wildcard is "*.example.com" when allowed; WildcardReason says why not.
	Wildcard, WildcardReason string
	// Owner and Repo are set for a request to a GitHub repository.
	Owner, Repo string
	SharedHost  bool
}

// Suggest builds the one-click options for a request.
func Suggest(host, method, escapedPath string) Suggestion {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	s := Suggestion{Host: host, Method: method, Path: escapedPath, SharedHost: SharedHost(host)}
	s.Wildcard, s.WildcardReason = ParentWildcard(host)
	if segments, err := NormalizePath(escapedPath); err == nil {
		parts := []string{}
		for _, seg := range segments {
			if seg.Opaque {
				break
			}
			parts = append(parts, seg.Value)
		}
		if len(parts) > 0 && len(parts) == len(segments) {
			parts = parts[:len(parts)-1]
		}
		if p, err := CanonicalPattern("/" + strings.Join(append(parts, "**"), "/")); err == nil {
			s.Pattern = p
		}
	}
	s.Owner, s.Repo, _ = GitHubProject(host, escapedPath)
	return s
}
