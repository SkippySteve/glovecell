package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/apiproviders"
)

func plainConfig() Config {
	return Config{Rules: []api.HTTPSRule{
		{Host: "deb.example.org", Methods: []string{"GET", "HEAD"}, Paths: []string{"/debian/"}, PlainHTTP: true},
		{Host: "deb.example.org", Methods: []string{"POST"}, Paths: []string{"/debian/upload"}},
		{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/"}},
		{Host: "github.com", Methods: []string{"GET"}, Paths: []string{"/"}, PlainHTTP: true},
	}}
}

type plainUpstream struct {
	mu   sync.Mutex
	seen []*http.Request
}

func (u *plainUpstream) requests() []*http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]*http.Request(nil), u.seen...)
}

func plainProxy(t *testing.T, cfg Config) (*url.URL, *plainUpstream) {
	t.Helper()
	log := &plainUpstream{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.mu.Lock()
		log.seen = append(log.seen, r.Clone(context.Background()))
		log.mu.Unlock()
		_, _ = io.WriteString(w, "package index")
	}))
	t.Cleanup(upstream.Close)
	cert, key, err := GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, cert, key)
	if err != nil {
		t.Fatal(err)
	}
	upstreamURL, _ := url.Parse(upstream.URL)
	// The test upstream listens on loopback, which dialPlain refuses; the
	// dialer has its own test below.
	p.PlainTransport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if _, port, _ := net.SplitHostPort(address); port != "80" {
			t.Errorf("plain dial to port %s", port)
		}
		return (&net.Dialer{}).DialContext(ctx, network, upstreamURL.Host)
	}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	proxyURL, _ := url.Parse(server.URL)
	return proxyURL, log
}

func TestPlainHTTPRules(t *testing.T) {
	proxyURL, log := plainProxy(t, plainConfig())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	send := func(method, target string, header http.Header) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, target, nil)
		for k, v := range header {
			req.Header[k] = v
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		return res
	}
	do := func(method, target string, header http.Header) (int, string) {
		t.Helper()
		res := send(method, target, header)
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, string(body)
	}
	for _, c := range []struct {
		method, target string
		header         http.Header
		status         int
		reason         string
	}{
		{"GET", "http://deb.example.org/debian/dists/stable/Release", http.Header{"Proxy-Authorization": {"Basic eDp5"}, "Proxy-Connection": {"keep-alive"}}, 200, ""},
		{"HEAD", "http://deb.example.org/debian/pool/a.deb", nil, 200, ""},
		// The HTTPS-only rule for this host does not carry over to http://.
		{"POST", "http://deb.example.org/debian/upload", nil, 403, reasonMethod},
		{"GET", "http://deb.example.org/private/", nil, 403, reasonPath},
		{"GET", "http://deb.example.org/debian/../private/", nil, 403, reasonUnsafePath},
		{"GET", "http://deb.example.org/debian/%2e%2e/private/", nil, 403, reasonMalformed},
		{"GET", "http://deb.example.org:8080/debian/", nil, 403, reasonMalformed},
		{"GET", "http://deb.example.org/debian/", http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}}, 403, reasonMalformed},
		{"GET", "http://deb.example.org/debian/", http.Header{"Authorization": {"Bearer " + apiproviders.CellTokenPrefix + "x"}}, 403, reasonPlainCredentials},
		// A host where the proxy adds credentials never gets plain HTTP, rule or not.
		{"GET", "http://github.com/", nil, 403, reasonPlainCredentials},
		// Hosts without a PlainHTTP rule keep "CONNECT required".
		{"GET", "http://api.example.com/", nil, 405, reasonConnect},
		{"GET", "http://unknown.example.net/", nil, 405, reasonConnect},
	} {
		name := c.method + " " + c.target
		if c.reason != "" {
			checkRefusal(t, name, send(c.method, c.target, c.header), c.status, refusalKinds[c.reason].proxyError, c.reason)
		} else if got, body := do(c.method, c.target, c.header); got != c.status {
			t.Errorf("%s: %d %q, want %d", name, got, body, c.status)
		}
	}
	seen := log.requests()
	if len(seen) != 2 {
		t.Fatalf("upstream saw %d requests, want the 2 allowed", len(seen))
	}
	for _, r := range seen {
		if r.Host != "deb.example.org" || !strings.HasPrefix(r.URL.Path, "/debian/") || r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Proxy-Connection") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("upstream request %s %s host %s header %v", r.Method, r.URL, r.Host, r.Header)
		}
	}
	// Recovery: refusals do not stick.
	if got, body := do("GET", "http://deb.example.org/debian/dists/stable/InRelease", nil); got != 200 || body != "package index" {
		t.Fatalf("allowed after refusals: %d %q", got, body)
	}
}

// For an absolute-form target the URL's host wins and the Host header is
// ignored (RFC 9112 section 3.2.2): a conflicting Host never reaches the
// server. User info in the target is refused.
func TestPlainHTTPRawTargets(t *testing.T) {
	proxyURL, log := plainProxy(t, plainConfig())
	send := func(raw string) int {
		t.Helper()
		conn, err := net.Dial("tcp", proxyURL.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprint(conn, raw)
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if got := send("GET http://user@deb.example.org/debian/ HTTP/1.1\r\nHost: deb.example.org\r\n\r\n"); got != 403 {
		t.Errorf("user info: status %d", got)
	}
	if got := send("GET http://Deb.example.org/debian/ HTTP/1.1\r\nHost: Deb.example.org\r\n\r\n"); got != 405 {
		t.Errorf("upper-case host: status %d", got)
	}
	if got := send("CONNECT deb.example.org:80 HTTP/1.1\r\nHost: deb.example.org:80\r\n\r\n"); got != 403 {
		t.Errorf("CONNECT to port 80: status %d", got)
	}
	if n := len(log.requests()); n != 0 {
		t.Fatalf("upstream saw %d requests after a refusal", n)
	}
	if got := send("GET http://deb.example.org/debian/ HTTP/1.1\r\nHost: evil.example.net\r\nConnection: close\r\n\r\n"); got != 200 {
		t.Errorf("conflicting Host: status %d", got)
	}
	seen := log.requests()
	if len(seen) != 1 || seen[0].Host != "deb.example.org" {
		t.Fatalf("upstream saw %d requests, host %v", len(seen), seen)
	}
}

func TestPlainHTTPDialer(t *testing.T) {
	s := &Server{}
	for _, address := range []string{"localhost:80", "127.0.0.1:80", "example.com:443", "example.com:8080"} {
		if conn, err := s.dialPlain(context.Background(), "tcp", address); err == nil {
			conn.Close()
			t.Errorf("dialPlain(%s) succeeded", address)
		}
	}
	s.Config.Platform.DenyAlways = []string{"blocked.example.com"}
	if _, err := s.dialPlain(context.Background(), "tcp", "blocked.example.com:80"); err == nil {
		t.Error("dialPlain reached a platform-denied host")
	}
}

func TestPlainHTTPValidation(t *testing.T) {
	ok := api.HTTPSRule{Host: "deb.example.org", Methods: []string{"GET"}, Paths: []string{"/"}, PlainHTTP: true}
	if err := Validate(Config{Rules: []api.HTTPSRule{ok}}); err != nil {
		t.Fatal(err)
	}
	for name, rule := range map[string]api.HTTPSRule{
		"wildcard":  {Host: "*.example.org", Methods: []string{"GET"}, Paths: []string{"/"}, PlainHTTP: true},
		"websocket": {Host: "deb.example.org", Methods: []string{"GET", WebSocketMethod}, Paths: []string{"/"}, PlainHTTP: true},
		"telemetry": {Host: "api.anthropic.com", Methods: []string{"POST"}, Paths: []string{"/"}, PlainHTTP: true},
	} {
		if err := Validate(Config{Rules: []api.HTTPSRule{rule}}); err == nil {
			t.Errorf("%s: plain rule accepted", name)
		}
	}
	if err := Validate(Config{PrivateHosts: []string{"git.internal.example"}, Rules: []api.HTTPSRule{{Host: "git.internal.example", Methods: []string{"GET"}, Paths: []string{"/"}, PlainHTTP: true}}}); err == nil {
		t.Error("plain rule on a private host accepted")
	}
	reference := api.HTTPSRule{Host: "deb.example.org", Methods: []string{"GET"}, Paths: []string{"/"}, PlainHTTP: true, Source: "git:reference-sources.yaml#debian"}
	if err := Validate(Config{Rules: []api.HTTPSRule{ok, reference}}); err == nil {
		t.Error("plain reference rule accepted")
	}
	if err := ProtectedHostConflict([]api.HTTPSRule{{Host: "api.github.com", Methods: []string{"GET"}, Paths: []string{"/"}, PlainHTTP: true}}, []string{"api.github.com"}); err == nil {
		t.Error("plain rule on a protected host accepted")
	}
	if got := PlainHosts([]api.HTTPSRule{ok, ok, {Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}, reference}); len(got) != 1 || got[0] != "deb.example.org" {
		t.Errorf("PlainHosts = %v", got)
	}
}
