package web

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestOIDCVerifiedLoginAndRejection(t *testing.T) {
	key, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	var issuer string
	var idToken, challenge string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys", "response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"keys": []map[string]string{{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "fixture", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
			http.Error(w, "PKCE mismatch", 400)
			return
		}
		writeJSON(w, map[string]any{"access_token": "fixture-access", "token_type": "Bearer", "id_token": idToken})
	})
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	issuer = server.URL
	auth, e := newOIDC(context.Background(), OIDCConfig{Issuer: issuer, ClientID: "client", ClientSecret: "secret", Origin: "https://projects.example.com", AllowedGroups: []string{"operators"}}, server.Client())
	if e != nil {
		t.Fatal(e)
	}
	sign := func(claims map[string]any) string {
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"fixture"}`))
		raw, _ := json.Marshal(claims)
		message := header + "." + base64.RawURLEncoding.EncodeToString(raw)
		hash := sha256.Sum256([]byte(message))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		return message + "." + base64.RawURLEncoding.EncodeToString(signature)
	}
	for _, test := range []struct {
		name   string
		modify func(map[string]any)
		want   int
	}{{"valid", func(map[string]any) {}, 303}, {"unauthorized group", func(c map[string]any) { c["groups"] = []string{"other"} }, 403}, {"wrong nonce", func(c map[string]any) { c["nonce"] = "other" }, 401}, {"wrong audience", func(c map[string]any) { c["aud"] = "another-client" }, 401}, {"expired", func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }, 401}, {"wrong issuer", func(c map[string]any) { c["iss"] = "https://evil.example.com" }, 401}} {
		t.Run(test.name, func(t *testing.T) {
			login := httptest.NewRecorder()
			auth.Login(login, httptest.NewRequest("GET", "/auth/login", nil))
			location, _ := url.Parse(login.Header().Get("Location"))
			query := location.Query()
			if query.Get("code_challenge_method") != "S256" {
				t.Fatal("PKCE missing")
			}
			challenge = query.Get("code_challenge")
			claims := map[string]any{"iss": issuer, "aud": "client", "sub": "person", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "nonce": query.Get("nonce"), "groups": []string{"operators"}}
			test.modify(claims)
			idToken = sign(claims)
			callback := httptest.NewRequest("GET", "/auth/callback?code=fixture&state="+query.Get("state"), nil)
			callback.AddCookie(login.Result().Cookies()[0])
			result := httptest.NewRecorder()
			auth.Callback(result, callback)
			if result.Code != test.want {
				t.Fatalf("got %d: %s", result.Code, result.Body.String())
			}
			if test.want == 303 {
				var sessionCookie *http.Cookie
				for _, cookie := range result.Result().Cookies() {
					if cookie.Name == "__Host-apc-session" {
						sessionCookie = cookie
					}
				}
				if sessionCookie == nil || !sessionCookie.Secure || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteLaxMode {
					t.Fatal("unsafe session cookie")
				}
				request := httptest.NewRequest("GET", "/", nil)
				request.AddCookie(sessionCookie)
				subject, ok := auth.Subject(request)
				if !ok || !strings.HasSuffix(subject, "#person") {
					t.Fatal("session missing")
				}
				out := httptest.NewRecorder()
				auth.Logout(out, request)
				if _, ok = auth.Subject(request); ok {
					t.Fatal("logout did not invalidate session")
				}
			}
			replay := httptest.NewRecorder()
			auth.Callback(replay, callback)
			if replay.Code == 303 && len(replay.Result().Cookies()) > 0 && replay.Result().Cookies()[0].Name == "__Host-apc-session" || replay.Code != 302 || replay.Header().Get("Location") != "/auth/login" {
				t.Fatalf("login transaction replay: got %d, want a fresh login and no session", replay.Code)
			}
			for _, c := range replay.Result().Cookies() {
				if c.Name == "__Host-apc-session" {
					t.Fatal("login transaction replay created a session")
				}
			}
		})
	}
	result := httptest.NewRecorder()
	auth.Callback(result, httptest.NewRequest("GET", "/auth/callback?code=x&state=other", nil))
	if result.Code != 302 || result.Header().Get("Location") != "/auth/login" {
		t.Fatalf("unbound login: got %d, want a fresh login", result.Code)
	}
}

// callbackFixture is an OIDC value whose identity provider is unreachable: a
// callback that passes the sign-in attempt checks fails at the code exchange
// with 401, which these tests treat as "attempt accepted".
func callbackFixture() *OIDC {
	return &OIDC{
		config:       OIDCConfig{Issuer: "https://issuer.example.com", Origin: "https://projects.example.com"},
		oauth:        oauth2.Config{ClientID: "client", ClientSecret: "secret", RedirectURL: "https://projects.example.com/auth/callback", Endpoint: oauth2.Endpoint{AuthURL: "https://issuer.example.com/authorize", TokenURL: "http://127.0.0.1:1/token"}},
		httpClient:   &http.Client{Timeout: 2 * time.Second},
		transactions: map[string]transaction{},
		sessions:     map[string]session{},
	}
}

func startLogin(t *testing.T, o *OIDC) (state string, cookie *http.Cookie) {
	t.Helper()
	w := httptest.NewRecorder()
	o.Login(w, httptest.NewRequest("GET", "/auth/login", nil))
	location, e := url.Parse(w.Header().Get("Location"))
	if e != nil || w.Code != 302 {
		t.Fatalf("login: %d %v", w.Code, e)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login set %d cookies", len(cookies))
	}
	return location.Query().Get("state"), cookies[0]
}

func TestOIDCLoginCookieAttributes(t *testing.T) {
	o := callbackFixture()
	state, c := startLogin(t, o)
	if c.Name != loginCookieName(state) || !strings.HasPrefix(c.Name, "__Host-") || c.Value != state {
		t.Fatalf("cookie %q not keyed by state", c.Name)
	}
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge != 600 {
		t.Fatalf("unsafe login cookie: %+v", c)
	}
	state2, c2 := startLogin(t, o)
	if state2 == state || c2.Name == c.Name {
		t.Fatal("two sign-in attempts share a cookie")
	}
}

func TestOIDCCallbackRecovery(t *testing.T) {
	retry := &http.Cookie{Name: loginRetryCookie, Value: "1"}
	for _, test := range []struct {
		name       string
		prepare    func(o *OIDC) (query string, cookies []*http.Cookie)
		wantCode   int
		wantTo     string
		wantRetry  bool // sets the retry cookie
		wantReason string
	}{
		{"valid attempt reaches the code exchange", func(o *OIDC) (string, []*http.Cookie) {
			state, c := startLogin(t, o)
			return "state=" + state + "&code=x", []*http.Cookie{c}
		}, 401, "", false, ""},
		{"missing cookie restarts login once", func(o *OIDC) (string, []*http.Cookie) {
			state, _ := startLogin(t, o)
			return "state=" + state, nil
		}, 302, "/auth/login", true, "missing_cookie"},
		{"missing state restarts login once", func(o *OIDC) (string, []*http.Cookie) {
			_, c := startLogin(t, o)
			return "code=x", []*http.Cookie{c}
		}, 302, "/auth/login", true, "missing_state"},
		{"cookie value for another state", func(o *OIDC) (string, []*http.Cookie) {
			state, c := startLogin(t, o)
			c.Value = "other"
			return "state=" + state, []*http.Cookie{c}
		}, 302, "/auth/login", true, "state_mismatch"},
		{"another attempt's cookie does not match", func(o *OIDC) (string, []*http.Cookie) {
			first, _ := startLogin(t, o)
			_, second := startLogin(t, o)
			return "state=" + first, []*http.Cookie{second}
		}, 302, "/auth/login", true, "missing_cookie"},
		{"attempt unknown to the controller (restart)", func(o *OIDC) (string, []*http.Cookie) {
			state, c := startLogin(t, o)
			o.transactions = map[string]transaction{}
			return "state=" + state, []*http.Cookie{c}
		}, 302, "/auth/login", true, "unknown_transaction"},
		{"expired attempt", func(o *OIDC) (string, []*http.Cookie) {
			state, c := startLogin(t, o)
			txn := o.transactions[state]
			txn.Expires = time.Now().Add(-time.Second)
			o.transactions[state] = txn
			return "state=" + state, []*http.Cookie{c}
		}, 302, "/auth/login", true, "expired_transaction"},
		{"second failure inside the retry window shows a page", func(o *OIDC) (string, []*http.Cookie) {
			state, _ := startLogin(t, o)
			return "state=" + state, []*http.Cookie{retry}
		}, 400, "", false, "missing_cookie"},
		{"already signed in goes to the console", func(o *OIDC) (string, []*http.Cookie) {
			o.sessions["sid"] = session{Subject: "s", Expires: time.Now().Add(time.Minute)}
			state, _ := startLogin(t, o)
			return "state=" + state, []*http.Cookie{{Name: "__Host-apc-session", Value: "sid"}}
		}, 303, "/", false, "missing_cookie"},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := callbackFixture()
			query, cookies := test.prepare(o)
			r := httptest.NewRequest("GET", "/auth/callback?"+query, nil)
			for _, c := range cookies {
				r.AddCookie(c)
			}
			w := httptest.NewRecorder()
			o.Callback(w, r)
			if w.Code != test.wantCode {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			if got := w.Header().Get("Location"); got != test.wantTo {
				t.Fatalf("redirect to %q, want %q", got, test.wantTo)
			}
			gotRetry := false
			for _, c := range w.Result().Cookies() {
				if c.Name == loginRetryCookie && c.MaxAge > 0 {
					gotRetry = true
				}
				if c.Name == "__Host-apc-session" {
					t.Fatal("a rejected callback created a session")
				}
			}
			if gotRetry != test.wantRetry {
				t.Fatalf("retry cookie set = %v, want %v", gotRetry, test.wantRetry)
			}
			if test.wantCode == 400 && !strings.Contains(w.Body.String(), `href="/auth/login"`) {
				t.Fatal("error page has no way to sign in again")
			}
		})
	}
}

// Two overlapping sign-ins from one browser (two tabs) both complete: each
// callback finds its own cookie, and one attempt cannot consume the other's.
func TestOIDCOverlappingAttempts(t *testing.T) {
	o := callbackFixture()
	s1, c1 := startLogin(t, o)
	s2, c2 := startLogin(t, o)
	for _, a := range []struct {
		state string
	}{{s1}, {s2}} {
		r := httptest.NewRequest("GET", "/auth/callback?code=x&state="+a.state, nil)
		r.AddCookie(c1)
		r.AddCookie(c2)
		w := httptest.NewRecorder()
		o.Callback(w, r)
		if w.Code != 401 {
			t.Fatalf("overlapping attempt rejected before the exchange: %d", w.Code)
		}
	}
}
