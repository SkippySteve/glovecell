package egressrules

import (
	"regexp"
	"slices"
	"strings"
)

var githubOwnerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
var githubRepoRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// ReleaseAssetHosts serve GitHub release downloads after a redirect from
// github.com/OWNER/REPO/releases/download/… or the releases API. The links are
// signed and short-lived, and the hosts are shared by every repository, so a
// GitHub grant allows GET there, nothing else. release-assets has served
// release downloads since 2025; objects and github-releases served them before
// and still answer older links.
var ReleaseAssetHosts = []string{"release-assets.githubusercontent.com", "objects.githubusercontent.com", "github-releases.githubusercontent.com"}

// githubRules expands github.com/OWNER/REPO (repo "" means every repository of
// the owner) into what clone, fetch, API reads, raw files, archives and
// release downloads use. Write adds git push, the repository's API write
// methods and release asset uploads.
func githubRules(owner, repo string, write bool) []Rule {
	read := []string{"GET", "HEAD"}
	names := []string{repo, repo + ".git"}
	r := repo
	if repo == "" {
		// "*" matches one segment, which includes "name.git".
		names, r = []string{"*"}, "*"
	}
	rules := []Rule{}
	add := func(host, path string, methods []string, purpose string) {
		rules = append(rules, Rule{Host: host, Path: path, Methods: methods, FoldCase: true, Purpose: purpose})
	}
	for _, n := range names {
		add("github.com", "/"+owner+"/"+n+"/info/refs", read, "git clone and fetch: list branches and tags")
		add("github.com", "/"+owner+"/"+n+"/git-upload-pack", []string{"POST"}, "git clone and fetch: download commits")
		if write {
			add("github.com", "/"+owner+"/"+n+"/git-receive-pack", []string{"POST"}, "git push")
		}
	}
	add("github.com", "/"+owner+"/"+r+"/releases/**", read, "release pages and release download links")
	add("github.com", "/"+owner+"/"+r+"/archive/**", read, "source archives (.zip, .tar.gz)")
	add("github.com", "/"+owner+"/"+r+"/raw/**", read, "raw file links")
	api := read
	purpose := "GitHub API: read the repository"
	if write {
		api = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}
		purpose = "GitHub API: read and change the repository (issues, pull requests, releases, contents)"
	}
	add("api.github.com", "/repos/"+owner+"/"+r+"/**", api, purpose)
	if write {
		add("uploads.github.com", "/repos/"+owner+"/"+r+"/releases/**", []string{"POST"}, "upload release assets")
	}
	add("raw.githubusercontent.com", "/"+owner+"/"+r+"/**", read, "raw file downloads")
	add("codeload.github.com", "/"+owner+"/"+r+"/**", read, "source archive downloads")
	add("media.githubusercontent.com", "/media/"+owner+"/"+r+"/**", read, "Git LFS file downloads")
	for _, host := range ReleaseAssetHosts {
		rules = append(rules, Rule{Host: host, Path: "/**", Methods: []string{"GET"}, Purpose: "release downloads (signed links shared by every repository)"})
	}
	return rules
}

// githubReserved are github.com first path segments that are not owners.
var githubReserved = []string{"about", "account", "apps", "codespaces", "collections", "contact", "copilot", "customer-stories", "dashboard", "enterprise", "events", "explore", "features", "github", "issues", "join", "login", "logout", "marketplace", "models", "new", "notifications", "orgs", "organizations", "pricing", "pulls", "readme", "search", "security", "sessions", "settings", "signup", "site", "sponsors", "stars", "team", "topics", "trending", "users", "watching"}

// GitHubProject finds OWNER and REPO in a request to a GitHub host, for the
// "Allow GitHub project" suggestion. It returns ok false for other hosts and
// for paths that do not name a repository.
func GitHubProject(host, escapedPath string) (owner, repo string, ok bool) {
	segments, err := NormalizePath(escapedPath)
	if err != nil {
		return "", "", false
	}
	value := func(i int) string {
		if i < len(segments) && !segments[i].Opaque {
			return segments[i].Value
		}
		return ""
	}
	first := 0
	switch strings.ToLower(host) {
	case "github.com":
		if slices.Contains(githubReserved, strings.ToLower(value(0))) {
			return "", "", false
		}
	case "raw.githubusercontent.com", "codeload.github.com":
	case "api.github.com", "uploads.github.com":
		if value(0) != "repos" {
			return "", "", false
		}
		first = 1
	case "media.githubusercontent.com":
		if value(0) != "media" {
			return "", "", false
		}
		first = 1
	default:
		return "", "", false
	}
	owner, repo = value(first), strings.TrimSuffix(value(first+1), ".git")
	if !githubOwnerRE.MatchString(owner) || !validRepo(repo) {
		return "", "", false
	}
	return owner, repo, true
}
