package proxy

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
)

const testWebSocketKey = "dGhlIHNhbXBsZSBub25jZQ=="

// echoUpgrade answers an RFC 6455 handshake, then echoes raw bytes. It records
// the headers it saw so tests can check nothing was added.
func echoUpgrade(seen chan<- http.Header) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			seen <- r.Header.Clone()
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.Write([]byte("plain"))
			return
		}
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
		rw.Flush()
		io.Copy(conn, rw)
	})
}

type wsHarness struct {
	proxy  *Server
	server *httptest.Server
	ca     *x509.CertPool
}

func newWSHarness(t *testing.T, cfg Config, upstream http.Handler) *wsHarness {
	t.Helper()
	up := httptest.NewUnstartedServer(upstream)
	up.EnableHTTP2 = false
	up.StartTLS()
	t.Cleanup(up.Close)
	cert, key, err := GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(cfg, cert, key)
	if err != nil {
		t.Fatal(err)
	}
	upURL, _ := url.Parse(up.URL)
	roots := x509.NewCertPool()
	roots.AddCert(up.Certificate())
	p.Transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	p.Transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upURL.Host)
	}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	ca := x509.NewCertPool()
	ca.AppendCertsFromPEM(cert)
	return &wsHarness{proxy: p, server: server, ca: ca}
}

// dial opens a CONNECT tunnel and TLS to host, speaking HTTP/1.1 only.
func (h *wsHarness) dial(t *testing.T, host string) (*tls.Conn, *bufio.Reader) {
	t.Helper()
	raw, err := net.Dial("tcp", strings.TrimPrefix(h.server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	raw.SetDeadline(time.Now().Add(10 * time.Second))
	io.WriteString(raw, "CONNECT "+host+":443 HTTP/1.1\r\nHost: "+host+":443\r\n\r\n")
	br := bufio.NewReader(raw)
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("CONNECT %s: %v %v", host, err, res)
	}
	conn := tls.Client(bufferedConn{raw, br}, &tls.Config{RootCAs: h.ca, ServerName: host, NextProtos: []string{"http/1.1"}})
	if err := conn.Handshake(); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

func handshake(host, path string, extra string) string {
	return "GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: " + testWebSocketKey + "\r\n" + extra + "\r\n"
}

func (h *wsHarness) upgrade(t *testing.T, host, request string) (int, *tls.Conn, *bufio.Reader) {
	t.Helper()
	conn, br := h.dial(t, host)
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, conn, br
}

func TestWebSocketThroughProxy(t *testing.T) {
	seen := make(chan http.Header, 4)
	h := newWSHarness(t, Config{Rules: []api.HTTPSRule{
		{Host: "*.example.com", Methods: []string{"GET", WebSocketMethod}, Paths: []string{"/term/*/ws"}},
	}}, echoUpgrade(seen))
	status, conn, br := h.upgrade(t, "a.example.com", handshake("a.example.com", "/term/7/ws?x=1", "Authorization: Bearer the-clients-own\r\n"))
	if status != 101 {
		t.Fatalf("upgrade: %d", status)
	}
	got := <-seen
	if got.Get("Authorization") != "Bearer the-clients-own" || got.Get("Upgrade") != "websocket" || got.Get("Proxy-Authorization") != "" {
		t.Errorf("upstream headers %v", got)
	}
	// Bytes after the handshake reach the upstream and come back.
	io.WriteString(conn, "ping-frame")
	buf := make([]byte, len("ping-frame"))
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping-frame" {
		t.Fatalf("echo: %q %v", buf, err)
	}
	conn.Close()
}

func TestWebSocketRefused(t *testing.T) {
	rules := []api.HTTPSRule{
		{Host: "*.example.com", Methods: []string{"GET", WebSocketMethod}, Paths: []string{"/ws"}},
		{Host: "get.example.org", Methods: []string{"GET"}, Paths: []string{"/"}},
	}
	h := newWSHarness(t, Config{Rules: rules, Platform: PlatformFloors{DenyAlways: []string{"denied.example.com"}}}, echoUpgrade(nil))
	for name, tc := range map[string]struct{ host, req string }{
		"GET alone does not allow upgrades": {"get.example.org", handshake("get.example.org", "/", "")},
		"path outside the rule":             {"a.example.com", handshake("a.example.com", "/other", "")},
		"dot segment":                       {"a.example.com", handshake("a.example.com", "/ws/..;/admin", "")},
		"escaped path":                      {"a.example.com", handshake("a.example.com", "/ws/%2e%2e/admin", "")},
		"alternate authority":               {"a.example.com", handshake("b.example.com", "/ws", "")},
		"POST upgrade":                      {"a.example.com", strings.Replace(handshake("a.example.com", "/ws", "Content-Length: 0\r\n"), "GET", "POST", 1)},
		"other protocol":                    {"a.example.com", strings.Replace(handshake("a.example.com", "/ws", ""), "Upgrade: websocket", "Upgrade: h2c", 1)},
		"missing key":                       {"a.example.com", strings.Replace(handshake("a.example.com", "/ws", ""), "Sec-WebSocket-Key: "+testWebSocketKey+"\r\n", "", 1)},
		"old version":                       {"a.example.com", strings.Replace(handshake("a.example.com", "/ws", ""), "Version: 13", "Version: 8", 1)},
		"request body":                      {"a.example.com", handshake("a.example.com", "/ws", "Content-Length: 3\r\n") + "abc"},
		"platform deny":                     {"denied.example.com", handshake("denied.example.com", "/ws", "")},
		"duplicate version":                 {"a.example.com", handshake("a.example.com", "/ws", "Sec-WebSocket-Version: 13\r\n")},
		"cell token":                        {"a.example.com", handshake("a.example.com", "/ws", "Authorization: Bearer apc-api-standin\r\n")},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "platform deny" {
				// A denied host never gets a tunnel at all.
				res, err := (&http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(mustURL(h.server.URL))}}).Get("https://denied.example.com/ws")
				if err == nil {
					res.Body.Close()
					t.Fatal("tunnel opened")
				}
				return
			}
			if status, _, _ := h.upgrade(t, tc.host, tc.req); status != 403 {
				t.Errorf("got %d want 403", status)
			}
		})
	}
}

// Hosts where the proxy adds credentials never upgrade, even with a rule.
func TestWebSocketRefusedOnCredentialHosts(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.github.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}}
	p, err := New(cfg, nil, nil)
	if err != nil {
		cert, key, _ := GenerateCA()
		if p, err = New(cfg, cert, key); err != nil {
			t.Fatal(err)
		}
	}
	for _, host := range []string{"api.github.com", "github.com", "api.anthropic.com", "chatgpt.com", "api.meta.ai"} {
		if !p.credentialHost(host) {
			t.Error("not a credential host:", host)
		}
	}
	req := httptest.NewRequest("GET", "https://api.github.com/", nil)
	req.Host = "api.github.com"
	req.URL = &url.URL{Path: "/"}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", testWebSocketKey)
	if !webSocketHandshake(req) {
		t.Fatal("handshake should be well formed")
	}
	if !p.webSocketRefused("api.github.com", req) {
		t.Error("upgrade allowed on a credential host")
	}
}

// A declined upgrade is a GET response: it reaches the worker only where a
// rule also allows GET.
func TestWebSocketUpstreamDeclines(t *testing.T) {
	declines := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "page body", 404) })
	only := newWSHarness(t, Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}}, declines)
	if status, _, _ := only.upgrade(t, "a.example.com", handshake("a.example.com", "/", "")); status != 502 {
		t.Errorf("WEBSOCKET-only rule: got %d want 502", status)
	}
	both := newWSHarness(t, Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{"GET", WebSocketMethod}, Paths: []string{"/"}}}}, declines)
	if status, _, _ := both.upgrade(t, "a.example.com", handshake("a.example.com", "/", "")); status != 404 {
		t.Errorf("GET and WEBSOCKET rule: got %d want the upstream's 404", status)
	}
}

// An upstream that answers 101 without the right Sec-WebSocket-Accept never
// gets a stream.
func TestWebSocketBadAccept(t *testing.T) {
	for name, accept := range map[string]string{"wrong": "Sec-WebSocket-Accept: AAAA\r\n", "missing": ""} {
		h := newWSHarness(t, Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}},
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, rw, _ := w.(http.Hijacker).Hijack()
				defer conn.Close()
				rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" + accept + "\r\n")
				rw.Flush()
				io.Copy(io.Discard, rw)
			}))
		if status, _, _ := h.upgrade(t, "a.example.com", handshake("a.example.com", "/", "")); status != 502 {
			t.Errorf("%s accept: got %d want 502", name, status)
		}
	}
}

// WEBSOCKET is a rule marker: a request whose literal method is WEBSOCKET is
// refused on both HTTP versions' shared check.
func TestWebSocketLiteralMethodRefused(t *testing.T) {
	h := newWSHarness(t, Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}}, echoUpgrade(nil))
	conn, br := h.dial(t, "a.example.com")
	io.WriteString(conn, "WEBSOCKET / HTTP/1.1\r\nHost: a.example.com\r\nContent-Length: 3\r\n\r\nabc")
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != 403 {
		t.Fatalf("literal WEBSOCKET method: %v %v", err, res)
	}
	if h.proxy.requestDenied("a.example.com", httptest.NewRequest(WebSocketMethod, "https://a.example.com/", nil)) != true {
		t.Error("requestDenied allowed a literal WEBSOCKET method")
	}
}

func TestWebSocketLimit(t *testing.T) {
	h := newWSHarness(t, Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}}, echoUpgrade(nil))
	for i := 0; i < maxWebSockets; i++ {
		if status, _, _ := h.upgrade(t, "a.example.com", handshake("a.example.com", "/", "")); status != 101 {
			t.Fatalf("socket %d: %d", i, status)
		}
	}
	if status, _, _ := h.upgrade(t, "a.example.com", handshake("a.example.com", "/", "")); status != 503 {
		t.Errorf("socket over the limit: %d", status)
	}
}

// The lifetime cap closes an open WebSocket from the proxy side. Recovery
// and shutdown cancel the same context.
func TestWebSocketLifetime(t *testing.T) {
	h := newWSHarness(t, Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}}, echoUpgrade(nil))
	h.proxy.webSocketLifetime = 300 * time.Millisecond
	status, conn, br := h.upgrade(t, "a.example.com", handshake("a.example.com", "/", ""))
	if status != 101 {
		t.Fatal(status)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Error("socket still open")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Error("socket not closed at its lifetime")
	}
}

func TestWebSocketMethodValidation(t *testing.T) {
	ok := Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}}
	if err := Validate(ok); err != nil {
		t.Fatal(err)
	}
	// GET-only rules and platform allows never imply WebSocket.
	if WebSocketAllowed(Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}}, "a.example.com", "/") {
		t.Error("GET implied WEBSOCKET")
	}
	if WebSocketAllowed(Config{Rules: []api.HTTPSRule{{Host: "a.example.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}, Source: "ref"}}}, "a.example.com", "/") {
		t.Error("reference rule allowed WEBSOCKET")
	}
	// Vendor telemetry endpoints stay POST-only even under a matching rule.
	if WebSocketAllowed(Config{Rules: []api.HTTPSRule{{Host: "ab.chatgpt.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}}, "ab.chatgpt.com", "/") {
		t.Error("WEBSOCKET allowed on a telemetry endpoint")
	}
	// A WEBSOCKET-only rule does not allow ordinary requests.
	if Allowed(ok, "a.example.com", "GET", "/") {
		t.Error("WEBSOCKET implied GET")
	}
}

func mustURL(s string) *url.URL { u, _ := url.Parse(s); return u }

// WEBSOCKET on a managed host is refused when the rule is saved, exact or by
// wildcard; GET there keeps its old behaviour.
func TestWebSocketOnProtectedHosts(t *testing.T) {
	protected := append(ManagedProviderHosts(), "github.com", "git.example.org")
	for _, rule := range []api.HTTPSRule{
		{Host: "api.anthropic.com", Methods: []string{"GET", WebSocketMethod}, Paths: []string{"/"}},
		{Host: "git.example.org", Methods: []string{WebSocketMethod}, Paths: []string{"/"}},
		{Host: "*.example.org", Methods: []string{WebSocketMethod}, Paths: []string{"/"}},
	} {
		err := ProtectedHostConflict([]api.HTTPSRule{rule}, protected)
		if err == nil || !strings.Contains(err.Error(), "WEBSOCKET is not available") {
			t.Errorf("%s: %v", rule.Host, err)
		}
	}
	if err := ProtectedHostConflict([]api.HTTPSRule{{Host: "api.anthropic.com", Methods: []string{"GET"}, Paths: []string{"/"}}}, protected); err != nil {
		t.Error("exact GET rule refused:", err)
	}
	if err := ProtectedHostConflict([]api.HTTPSRule{{Host: "a.example.com", Methods: []string{WebSocketMethod}, Paths: []string{"/"}}}, protected); err != nil {
		t.Error("unmanaged host refused:", err)
	}
}
