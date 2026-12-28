package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/projects"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

func git(ctx context.Context, args ...string) error {
	c := exec.CommandContext(ctx, "git", args...)
	c.Stdout = io.Discard
	c.Stderr = io.Discard
	if e := c.Run(); e != nil {
		return errors.New("git operation failed; verify repository credentials and HTTPS policy")
	}
	return nil
}

// sshForges are hosts whose SSH remotes have an HTTPS twin at the same path.
// A cell has no SSH route (its proxy takes only CONNECT to HTTPS ports), so a
// git@host: remote or submodule would fail; rewritten, it goes through the
// proxy and its rules like any HTTPS fetch. It grants nothing the agent could
// not already do by typing the HTTPS URL.
var sshForges = []string{"github.com", "gitlab.com", "bitbucket.org", "codeberg.org"}

// rewriteSSHRemotes adds url.<https>.insteadOf entries for the forges and the
// project's own Git host. Each value is replaced in place, so a restart does
// not add duplicates.
func rewriteSSHRemotes(ctx context.Context, origin string) error {
	type twin struct{ https, host string }
	twins := make([]twin, 0, len(sshForges)+1)
	for _, host := range sshForges {
		twins = append(twins, twin{"https://" + host + "/", host})
	}
	if u, err := url.Parse(origin); err == nil && u.Scheme == "https" && u.User == nil && u.Hostname() != "" && !slices.Contains(sshForges, u.Host) {
		twins = append(twins, twin{"https://" + u.Host + "/", u.Hostname()})
	}
	for _, t := range twins {
		for _, from := range []string{"git@" + t.host + ":", "ssh://git@" + t.host + "/"} {
			if err := git(ctx, "config", "--global", "--fixed-value", "--replace-all", "url."+t.https+".insteadOf", from, from); err != nil {
				return err
			}
		}
	}
	return nil
}

func Credential() error {
	// Git invokes helpers for get/store/erase. Secrets are returned only for get.
	if len(os.Args) > 2 && os.Args[2] != "get" {
		return nil
	}
	return credential(os.Stdin, os.Stdout, "/identity", os.Getenv("GIT_HOST"), os.Getenv("GIT_REPOSITORY"))
}
func credential(in io.Reader, out io.Writer, directory, host, repository string) error {
	// Git asks for credentials with useHttpPath enabled. Never answer for another repository.
	raw, e := io.ReadAll(io.LimitReader(in, (16<<10)+1))
	if e != nil {
		return e
	}
	if len(raw) > 16<<10 {
		return errors.New("credential request too large")
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.ContainsAny(line, "\r\x00") {
			return errors.New("invalid credential request")
		}
		// Git documents array attributes as multi-valued. They do not select credentials.
		if strings.HasSuffix(k, "[]") {
			continue
		}
		if _, exists := values[k]; exists {
			return errors.New("duplicate credential field")
		}
		values[k] = v
	}
	if values["protocol"] != "https" {
		return nil
	}
	if host == "" || repository == "" || values["host"] != host || (values["path"] != repository+".git" && values["path"] != repository) {
		entries, err := projects.Read(filepath.Join(directory, "projects.json"))
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if strings.TrimPrefix(entry.Origin, "https://") == values["host"] && (values["path"] == entry.Repository+".git" || values["path"] == entry.Repository) && entry.Token != "" {
				_, err = fmt.Fprintf(out, "username=%s\npassword=%s\n\n", entry.Username, entry.Token)
				return err
			}
		}
		return nil
	}
	username, e := os.ReadFile(filepath.Join(directory, "username"))
	if e != nil {
		return e
	}
	token, e := os.ReadFile(filepath.Join(directory, "token"))
	if e != nil {
		return e
	}
	user, password := strings.TrimSpace(string(username)), strings.TrimSpace(string(token))
	if user == "" || password == "" || strings.ContainsAny(user+password, "\r\n\x00") {
		return errors.New("invalid credential material")
	}
	_, e = fmt.Fprintf(out, "username=%s\npassword=%s\n\n", user, password)
	return e
}
func Run(ctx context.Context) error {
	username, err := os.ReadFile("/identity/username")
	if err != nil {
		return errors.New("project Git author identity unavailable")
	}
	entries, err := projects.Read("/identity/projects.json")
	if err != nil {
		return err
	}
	if err := run(ctx, "/workspace", "/etc/ssl/certs/ca-certificates.crt", "/trust/ca.crt", os.Getenv("GIT_ORIGIN")+"/"+os.Getenv("GIT_REPOSITORY")+".git", os.Getenv("GIT_WORK_BRANCH"), strings.TrimSpace(string(username))); err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if err := os.Remove("/workspace/.ready"); err != nil {
		return err
	}
	if err := projects.Prepare(ctx, "/workspace", entries); err != nil {
		return err
	}
	return os.WriteFile("/workspace/.ready", []byte("prepared\n"), 0600)
}
func run(ctx context.Context, workspace, rootsPath, trustPath, origin, branch, username string) error {
	if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`).MatchString(username) {
		return errors.New("invalid project Git author identity")
	}
	home := filepath.Join(workspace, "home")
	// A previous readiness marker must not survive a failed resume fetch.
	if e := os.Remove(filepath.Join(workspace, ".ready")); e != nil && !os.IsNotExist(e) {
		return e
	}
	if e := os.MkdirAll(home, 0700); e != nil {
		return e
	}
	roots, e := os.ReadFile(rootsPath)
	if e != nil {
		return e
	}
	ca, e := os.ReadFile(trustPath)
	if e != nil {
		return e
	}
	if e = os.WriteFile(filepath.Join(home, "ca-bundle.crt"), append(roots, ca...), 0600); e != nil {
		return e
	}
	if e = git(ctx, "config", "--global", "--replace-all", "credential.helper", "!/usr/local/bin/agent-project-controller credential"); e != nil {
		return e
	}
	if e = git(ctx, "config", "--global", "credential.useHttpPath", "true"); e != nil {
		return e
	}
	if e = git(ctx, "config", "--global", "http.sslCAInfo", filepath.Join(home, "ca-bundle.crt")); e != nil {
		return e
	}
	if e = rewriteSSHRemotes(ctx, origin); e != nil {
		return e
	}
	target := filepath.Join(workspace, "repo")
	if _, e = os.Stat(filepath.Join(target, ".git")); os.IsNotExist(e) {
		// Clone to a staging directory, then rename. Interrupted clones are never treated as prepared projects.
		stage := filepath.Join(workspace, ".clone")
		if e = os.RemoveAll(stage); e != nil {
			return e
		}
		if e = git(ctx, "clone", "--", origin, stage); e != nil {
			return e
		}
		if branch != "" {
			if e = git(ctx, "-C", stage, "switch", "-c", branch); e != nil {
				return e
			}
		}
		if e = os.Rename(stage, target); e != nil {
			return e
		}
	} else if e != nil {
		return e
	} else {
		if e = git(ctx, "-C", target, "remote", "set-url", "origin", origin); e != nil {
			return e
		}
		if e = git(ctx, "-C", target, "fetch", "origin"); e != nil {
			return e
		}
	}
	for key, value := range map[string]string{"user.name": username, "user.email": username + "@agentwork.invalid"} {
		command := exec.CommandContext(ctx, "git", "-C", target, "config", "--get", key)
		existing, err := command.Output()
		if err == nil && strings.TrimSpace(string(existing)) != "" {
			continue
		}
		var exit *exec.ExitError
		if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
			return errors.New("project Git author configuration unavailable")
		}
		if err := git(ctx, "-C", target, "config", key, value); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(workspace, ".ready"), []byte("prepared\n"), 0600)
}
