package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type OIDCConfig struct {
	Issuer, ClientID, ClientSecret, Origin, GroupsClaim string
	Scopes, AllowedGroups, AllowedSubjects              []string
	// ApproverGroups may approve or deny access requests and revoke
	// approvals (D13). Empty means nobody can. ApproverGroupsClaim names the
	// ID token claim holding them; it defaults to GroupsClaim.
	ApproverGroups      []string
	ApproverGroupsClaim string
}

// A sign-in attempt has its own cookie, named after the state it carries, so
// several attempts from one browser (two tabs, a restored tab, a prefetch)
// can be in flight at once without overwriting each other. The attempt lasts
// loginTTL, long enough for a password and a second factor.
const (
	loginCookiePrefix = "__Host-apc-login-"
	loginTTL          = 10 * time.Minute
	// loginRetryCookie marks one automatic restart of a failed sign-in. While
	// it is present a second failure shows a page instead of restarting again.
	loginRetryCookie = "__Host-apc-relogin"
	loginRetryTTL    = 30 * time.Second
)

// loginCookieName is the cookie that binds one browser to one sign-in attempt.
func loginCookieName(state string) string {
	sum := sha256.Sum256([]byte(state))
	return loginCookiePrefix + hex.EncodeToString(sum[:8])
}

func loginCookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
}

type transaction struct {
	Nonce, Verifier string
	Expires         time.Time
}
type session struct {
	Subject string
	Expires time.Time
	// ApproverGroup is the approver group the identity held at sign-in, or
	// "". Sessions last at most 15 minutes, so a removed membership ends
	// approval rights within that time.
	ApproverGroup string
}
type OIDC struct {
	config       OIDCConfig
	oauth        oauth2.Config
	verifier     *oidc.IDTokenVerifier
	httpClient   *http.Client
	mu           sync.Mutex
	transactions map[string]transaction
	sessions     map[string]session
}

func NewOIDC(ctx context.Context, c OIDCConfig) (*OIDC, error) {
	for _, origin := range []string{c.Issuer, c.Origin} {
		u, e := url.Parse(origin)
		if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, errors.New("OIDC issuer and application origin must use HTTPS")
		}
	}
	if c.ClientID == "" || c.ClientSecret == "" || len(c.AllowedGroups)+len(c.AllowedSubjects) == 0 {
		return nil, errors.New("OIDC client credentials and explicit operator groups or subjects required")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	return newOIDC(ctx, c, client)
}
func newOIDC(ctx context.Context, c OIDCConfig, client *http.Client) (*OIDC, error) {
	ctx = oidc.ClientContext(ctx, client)
	provider, e := oidc.NewProvider(ctx, c.Issuer)
	if e != nil {
		return nil, errors.New("OIDC discovery failed")
	}
	scopes := []string{oidc.ScopeOpenID}
	for _, s := range c.Scopes {
		if s != "" && s != oidc.ScopeOpenID {
			scopes = append(scopes, s)
		}
	}
	if c.GroupsClaim == "" {
		c.GroupsClaim = "groups"
	}
	if c.ApproverGroupsClaim == "" {
		c.ApproverGroupsClaim = c.GroupsClaim
	}
	return &OIDC{config: c, oauth: oauth2.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Endpoint: provider.Endpoint(), RedirectURL: c.Origin + "/auth/callback", Scopes: scopes}, verifier: provider.VerifierContext(ctx, &oidc.Config{ClientID: c.ClientID}), httpClient: client, transactions: map[string]transaction{}, sessions: map[string]session{}}, nil
}
func randomID() (string, error) {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func (o *OIDC) prune() {
	now := time.Now()
	for k, v := range o.transactions {
		if now.After(v.Expires) {
			delete(o.transactions, k)
		}
	}
	for k, v := range o.sessions {
		if now.After(v.Expires) {
			delete(o.sessions, k)
		}
	}
}
func (o *OIDC) Login(w http.ResponseWriter, r *http.Request) {
	state, e := randomID()
	if e != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	nonce, e := randomID()
	if e != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	txn := transaction{Nonce: nonce, Verifier: oauth2.GenerateVerifier(), Expires: time.Now().Add(loginTTL)}
	o.mu.Lock()
	o.prune()
	if len(o.transactions) >= 1024 {
		o.mu.Unlock()
		http.Error(w, "login busy", 503)
		return
	}
	o.transactions[state] = txn
	o.mu.Unlock()
	http.SetCookie(w, loginCookie(loginCookieName(state), state, int(loginTTL.Seconds())))
	http.Redirect(w, r, o.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(txn.Verifier)), http.StatusFound)
}
func (o *OIDC) Callback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	name := loginCookieName(state)
	cookie, e := r.Cookie(name)
	switch {
	case state == "":
		o.restartLogin(w, r, "missing_state", "")
		return
	case e != nil:
		o.restartLogin(w, r, "missing_cookie", "")
		return
	case !equal(cookie.Value, state):
		o.restartLogin(w, r, "state_mismatch", name)
		return
	}
	o.mu.Lock()
	txn, ok := o.transactions[state]
	delete(o.transactions, state)
	o.mu.Unlock()
	http.SetCookie(w, loginCookie(name, "", -1))
	if !ok || time.Now().After(txn.Expires) {
		reason := "unknown_transaction"
		if ok {
			reason = "expired_transaction"
		}
		o.restartLogin(w, r, reason, "")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	ctx = oidc.ClientContext(ctx, o.httpClient)
	token, e := o.oauth.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(txn.Verifier))
	if e != nil {
		http.Error(w, "login exchange failed", 401)
		return
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		http.Error(w, "identity token required", 401)
		return
	}
	id, e := o.verifier.Verify(ctx, raw)
	if e != nil || id.Nonce != txn.Nonce || id.Subject == "" {
		http.Error(w, "identity verification failed", 401)
		return
	}
	var claims map[string]any
	if e = id.Claims(&claims); e != nil || !o.allowed(id.Subject, claims) {
		http.Error(w, "operator access is not granted to this identity", 403)
		return
	}
	sid, e := randomID()
	if e != nil {
		http.Error(w, "login unavailable", 503)
		return
	}
	expires := time.Now().Add(15 * time.Minute)
	if id.Expiry.Before(expires) {
		expires = id.Expiry
	}
	o.mu.Lock()
	o.prune()
	if len(o.sessions) >= 4096 {
		o.mu.Unlock()
		http.Error(w, "login busy", 503)
		return
	}
	o.sessions[sid] = session{Subject: o.config.Issuer + "#" + id.Subject, Expires: expires, ApproverGroup: o.approverGroup(claims)}
	o.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "__Host-apc-session", Value: sid, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(time.Until(expires).Seconds())})
	http.SetCookie(w, loginCookie(loginRetryCookie, "", -1))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// restartLogin answers a callback that does not match a sign-in attempt of
// this browser: a second tab that started another attempt, a callback URL
// opened twice, a page restored from history, an attempt older than loginTTL,
// or one started before a controller restart. None of these is an attack that
// a dead-end error would help against, and none lets anyone in: no session is
// created here. If the browser already has a session it goes to the console;
// otherwise it gets one fresh authorization request (new state, nonce and PKCE
// verifier), at most once per loginRetryTTL, then a page with a link.
// clear names a stale login cookie to remove.
func (o *OIDC) restartLogin(w http.ResponseWriter, r *http.Request, reason, clear string) {
	logins := 0
	for _, c := range r.Cookies() {
		if strings.HasPrefix(c.Name, loginCookiePrefix) {
			logins++
		}
	}
	_, signedIn := o.session(r)
	_, e := r.Cookie(loginRetryCookie)
	retried := e == nil
	action := "restart_login"
	switch {
	case signedIn:
		action = "signed_in"
	case retried:
		action = "error_page"
	}
	// Reason codes only: no state, code or cookie values.
	slog.InfoContext(r.Context(), "login callback rejected", "reason", reason, "action", action, "login_cookies", logins, "signed_in", signedIn, "host_is_origin", r.Host == o.originHost())
	if clear != "" {
		http.SetCookie(w, loginCookie(clear, "", -1))
	}
	switch action {
	case "signed_in":
		http.Redirect(w, r, "/", http.StatusSeeOther)
	case "restart_login":
		http.SetCookie(w, loginCookie(loginRetryCookie, "1", int(loginRetryTTL.Seconds())))
		http.Redirect(w, r, "/auth/login", http.StatusFound)
	default:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Sign-in did not finish</title><link rel="stylesheet" href="/style.css"><main class="plain"><h1>Sign-in did not finish</h1><p>The sign-in attempt could not be matched to this browser. Close other console tabs and try again.</p><p><a class="button primary" href="/auth/login">Sign in again</a></p></main></html>`)
	}
}

func (o *OIDC) originHost() string {
	u, e := url.Parse(o.config.Origin)
	if e != nil {
		return ""
	}
	return u.Host
}
func (o *OIDC) allowed(subject string, claims map[string]any) bool {
	for _, s := range o.config.AllowedSubjects {
		if subject == s {
			return true
		}
	}
	groups, ok := claims[o.config.GroupsClaim].([]any)
	if !ok {
		return false
	}
	for _, g := range groups {
		value, ok := g.(string)
		if !ok {
			continue
		}
		for _, allowed := range o.config.AllowedGroups {
			if value == allowed {
				return true
			}
		}
	}
	return false
}

// claimStrings reads a claim that is a list of strings or one string.
func claimStrings(claims map[string]any, name string) []string {
	switch v := claims[name].(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, g := range v {
			if s, ok := g.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// approverGroup returns the first configured approver group the identity
// holds, or "".
func (o *OIDC) approverGroup(claims map[string]any) string {
	for _, g := range claimStrings(claims, o.config.ApproverGroupsClaim) {
		for _, allowed := range o.config.ApproverGroups {
			if g != "" && g == allowed {
				return g
			}
		}
	}
	return ""
}

func (o *OIDC) session(r *http.Request) (session, bool) {
	cookie, e := r.Cookie("__Host-apc-session")
	if e != nil {
		return session{}, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	sess, ok := o.sessions[cookie.Value]
	if !ok {
		return session{}, false
	}
	if time.Now().After(sess.Expires) {
		delete(o.sessions, cookie.Value)
		return session{}, false
	}
	return sess, true
}

func (o *OIDC) Subject(r *http.Request) (string, bool) {
	sess, ok := o.session(r)
	return sess.Subject, ok
}

// ApproverGroup returns the approver group of the request's session, or "".
func (o *OIDC) ApproverGroup(r *http.Request) string {
	sess, _ := o.session(r)
	return sess.ApproverGroup
}

// Approvers reports whether any approver group is configured.
func (o *OIDC) Approvers() bool { return o != nil && len(o.config.ApproverGroups) > 0 }
func (o *OIDC) Logout(w http.ResponseWriter, r *http.Request) {
	if c, e := r.Cookie("__Host-apc-session"); e == nil {
		o.mu.Lock()
		delete(o.sessions, c.Value)
		o.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: "__Host-apc-session", Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}
func list(raw string) []string {
	result := []string{}
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s != "" {
			result = append(result, s)
		}
	}
	return result
}
func CSV(raw string) []string { return list(raw) }
