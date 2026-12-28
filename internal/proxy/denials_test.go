package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
)

// A path marker that must never come back in a refusal body.
const refusalMarker = "/marker-7f3a"

func refusalProxy(t *testing.T, cfg Config) (proxyURL *url.URL, ca *x509.CertPool) {
	t.Helper()
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("allowed"))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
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
	roots := x509.NewCertPool()
	roots.AddCert(upstream.Certificate())
	p.Transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	p.Transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstreamURL.Host)
	}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	proxyURL, _ = url.Parse(server.URL)
	ca = x509.NewCertPool()
	ca.AppendCertsFromPEM(cert)
	return proxyURL, ca
}

// checkRefusal asserts the status, the Proxy-Status header and a body that
// names the reason, gives guidance and does not echo the request.
func checkRefusal(t *testing.T, name string, res *http.Response, status int, proxyError, reason string) {
	t.Helper()
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != status {
		t.Errorf("%s: status %d, want %d (body %q)", name, res.StatusCode, status, body)
		return
	}
	want := fmt.Sprintf("glovecell; error=%s; details=%q", proxyError, reason)
	if got := res.Header.Get("Proxy-Status"); got != want {
		t.Errorf("%s: Proxy-Status %q, want %q", name, got, want)
	}
	lines := strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], " ("+reason+")") || lines[1] != refusalKinds[reason].hint {
		t.Errorf("%s: body %q", name, body)
	}
	if strings.Contains(string(body), refusalMarker) {
		t.Errorf("%s: body echoes the request path: %q", name, body)
	}
}

func TestRefusalsNameTheReason(t *testing.T) {
	cfg := Config{
		Platform: PlatformFloors{DenyAlways: []string{"blocked.example.com"}},
		Rules: []api.HTTPSRule{
			{Host: "git.example.com", Methods: []string{"GET"}, Paths: []string{"/repo.git"}},
			{Host: "api.anthropic.com", Methods: []string{"POST"}, Paths: []string{"/v1/messages"}},
		},
	}
	proxyURL, ca := refusalProxy(t, cfg)
	cases := []struct {
		name, method, url  string
		status             int
		proxyError, reason string
	}{
		{"method", "POST", "https://git.example.com/repo.git" + refusalMarker, 403, "http_request_denied", reasonMethod},
		{"path", "GET", "https://git.example.com" + refusalMarker, 403, "http_request_denied", reasonPath},
		{"unsafe path", "GET", "https://git.example.com/repo.git/../admin" + refusalMarker, 403, "http_request_denied", reasonUnsafePath},
		{"encoded target", "GET", "https://git.example.com/repo.git/%2e%2e" + refusalMarker, 403, "http_request_error", reasonMalformed},
		{"telemetry off", "POST", "https://api.anthropic.com/api/event_logging/batch", 403, "http_request_denied", reasonTelemetryOff},
	}
	for _, h2 := range []bool{false, true} {
		next := []string{"http/1.1"}
		if h2 {
			next = []string{"h2"}
		}
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), ForceAttemptHTTP2: h2, TLSClientConfig: &tls.Config{RootCAs: ca, NextProtos: next}}}
		for _, c := range cases {
			name := fmt.Sprintf("%s (h2=%v)", c.name, h2)
			req, _ := http.NewRequest(c.method, c.url, nil)
			res, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := res.ProtoMajor == 2; got != h2 {
				t.Fatalf("%s: HTTP/%d, want h2=%v", name, res.ProtoMajor, h2)
			}
			checkRefusal(t, name, res, c.status, c.proxyError, c.reason)
		}
		// Recovery: an allowed request reaches the server and carries no
		// Proxy-Status of ours.
		res, err := client.Get("https://git.example.com/repo.git/info/refs")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || string(body) != "allowed" || res.Header.Get("Proxy-Status") != "" {
			t.Fatalf("allowed request (h2=%v): %d %q %q", h2, res.StatusCode, body, res.Header.Get("Proxy-Status"))
		}
	}
}

func TestRefusalsTelemetryMethod(t *testing.T) {
	proxyURL, ca := refusalProxy(t, Config{VendorTelemetry: true, Rules: []api.HTTPSRule{{Host: "git.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}})
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: ca}}}
	res, err := client.Get("https://api.anthropic.com/api/event_logging/batch")
	if err != nil {
		t.Fatal(err)
	}
	checkRefusal(t, "telemetry GET", res, 403, "http_request_denied", reasonMethod)
}

func TestRefusalsOnConnect(t *testing.T) {
	cfg := Config{
		Platform: PlatformFloors{DenyAlways: []string{"blocked.example.com"}},
		Rules:    []api.HTTPSRule{{Host: "git.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}},
	}
	proxyURL, _ := refusalProxy(t, cfg)
	connect := func(target string) *http.Response {
		t.Helper()
		conn, err := net.Dial("tcp", proxyURL.Host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		res, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: "CONNECT"})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	checkRefusal(t, "no rule", connect("unknown.example.com:443"), 403, "http_request_denied", reasonNoRule)
	checkRefusal(t, "port", connect("git.example.com:22"), 403, "http_request_denied", reasonPort)
	checkRefusal(t, "platform", connect("blocked.example.com:443"), 403, "destination_ip_prohibited", reasonPlatformDenied)
	checkRefusal(t, "upper case", connect("Git.example.com:443"), 403, "http_request_error", reasonMalformed)
	checkRefusal(t, "no port", connect("git.example.com"), 403, "http_request_error", reasonMalformed)

	res, err := http.Get(proxyURL.String() + refusalMarker)
	if err != nil {
		t.Fatal(err)
	}
	checkRefusal(t, "plain http", res, 405, "http_request_error", reasonConnect)

	// Recovery: an allowed host still gets its tunnel.
	if res := connect("git.example.com:443"); res.StatusCode != 200 {
		t.Fatalf("allowed CONNECT: %d", res.StatusCode)
	}
}

func TestRefusalsOnWebSocket(t *testing.T) {
	proxyURL, ca := refusalProxy(t, Config{Rules: []api.HTTPSRule{{Host: "git.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}})
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{RootCAs: ca, NextProtos: []string{"http/1.1"}}}}
	req, _ := http.NewRequest("GET", "https://git.example.com/socket", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", testWebSocketKey)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	checkRefusal(t, "websocket without rule", res, 403, "http_request_denied", reasonWebSocket)
}

// Every reason code has an RFC 9209 error type, a hint, and a row in the
// public list, so agents can rely on the codes.
func TestRefusalReasonsDocumented(t *testing.T) {
	src, err := os.ReadFile("denials.go")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile("../../docs/proxy-refusals.md")
	if err != nil {
		t.Fatal(err)
	}
	// RFC 9209 section 2.3 error types the proxy uses.
	known := map[string]bool{"http_request_denied": true, "http_request_error": true, "destination_ip_prohibited": true, "destination_unavailable": true, "connection_limit_reached": true, "http_upgrade_failed": true, "http_response_body_size": true, "proxy_internal_error": true, "proxy_configuration_error": true}
	codes := regexp.MustCompile(`(?m)^\s+reason\w+\s+= "([a-z0-9-]+)"$`).FindAllStringSubmatch(string(src), -1)
	if len(codes) != len(refusalKinds) {
		t.Fatalf("%d reason constants, %d refusal kinds", len(codes), len(refusalKinds))
	}
	for _, m := range codes {
		kind, ok := refusalKinds[m[1]]
		if !ok || kind.hint == "" || !known[kind.proxyError] {
			t.Errorf("reason %s: kind %+v", m[1], kind)
		}
		if !strings.Contains(string(doc), "`"+m[1]+"`") {
			t.Errorf("reason %s missing from docs/proxy-refusals.md", m[1])
		}
		if !strings.Contains(string(doc), "`"+m[1]+"` | `"+kind.proxyError+"`") {
			t.Errorf("reason %s: docs/proxy-refusals.md does not give error type %s", m[1], kind.proxyError)
		}
	}
}
