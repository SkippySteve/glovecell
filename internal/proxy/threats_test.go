package proxy

// Threat tests: one test per weakness class in docs/proxy-threat-tests.md.
// Each class is a way an egress proxy can be talked into sending something
// its rules do not allow. When a class's row changes, its test changes in the
// same commit.

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
)

// Class: lookup before authorization. A name the rules do not allow is never
// resolved or dialled (a DNS query is itself a way out), and no leaf
// certificate is minted for it. A tunnel to an allowed host dials only when a
// request inside it is allowed.
func TestThreatNoLookupBeforeAuthorization(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/v1/"}}}}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), false)
	var dials atomic.Int32
	dial := c.proxy.Transport.DialContext
	c.proxy.Transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		return dial(ctx, network, address)
	}
	for _, target := range []string{"c2lnbmFs.0001.exfil.example.net:443", "api.example.com:8443", "API.example.com:443", "api.example.com"} {
		raw, err := net.Dial("tcp", c.proxyURL.Host)
		if err != nil {
			t.Fatal(err)
		}
		raw.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(raw, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
		res, err := http.ReadResponse(bufio.NewReader(raw), nil)
		raw.Close()
		if err != nil || res.StatusCode != 403 || res.Header.Get("Proxy-Status") == "" {
			t.Errorf("CONNECT %s: %v %v", target, err, res)
		}
	}
	// An allowed host: the tunnel opens, but nothing is dialled until an
	// allowed request arrives, and a refused one dials nothing.
	conn := c.tunnel(t, "api.example.com", "http/1.1")
	io.WriteString(conn, "GET /admin HTTP/1.1\r\nHost: api.example.com\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkRefusal(t, "refused in tunnel", res, 403, "http_request_denied", reasonPath)
	if n := dials.Load(); n != 0 {
		t.Fatalf("%d upstream dials before any allowed request", n)
	}
	c.proxy.mu.Lock()
	minted := len(c.proxy.certs)
	_, other := c.proxy.certs["c2lnbmFs.0001.exfil.example.net"]
	c.proxy.mu.Unlock()
	if minted != 1 || other {
		t.Fatalf("leaf certificates minted: %d (refused host: %v)", minted, other)
	}
}

// Class: method and path override headers. Some servers run the method in
// X-HTTP-Method-Override (and similar) or the path in X-Original-URL instead
// of the request line's. A method override passes only when the rules also
// allow that method on the path; a path rewrite header never passes. The
// same holds on HTTP/1.1, HTTP/2, plain http:// and WebSocket handshakes.
func TestThreatOverrideHeaders(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{
		{Host: "api.example.com", Methods: []string{"POST"}, Paths: []string{"/v1/"}},
		{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/v1/search"}},
	}}
	cases := []struct {
		name, method, path string
		header             http.Header
		status             int
	}{
		{"no override", "POST", "/v1/items", nil, 200},
		{"override to an allowed method", "POST", "/v1/search", http.Header{"X-Http-Method-Override": {"GET"}}, 200},
		{"override in lower case", "POST", "/v1/search", http.Header{"X-Http-Method-Override": {"get"}}, 200},
		{"override to DELETE", "POST", "/v1/items", http.Header{"X-Http-Method-Override": {"DELETE"}}, 403},
		{"X-HTTP-Method", "POST", "/v1/items", http.Header{"X-Http-Method": {"PUT"}}, 403},
		{"X-Method-Override", "POST", "/v1/items", http.Header{"X-Method-Override": {"PATCH"}}, 403},
		{"GET allowed elsewhere only", "POST", "/v1/items", http.Header{"X-Http-Method-Override": {"GET"}}, 403},
		{"list of methods", "POST", "/v1/search", http.Header{"X-Http-Method-Override": {"GET, DELETE"}}, 403},
		{"second value", "POST", "/v1/search", http.Header{"X-Http-Method-Override": {"GET", "DELETE"}}, 403},
		{"not a method", "POST", "/v1/search", http.Header{"X-Http-Method-Override": {"WEBSOCKET"}}, 403},
		{"X-Original-URL", "POST", "/v1/items", http.Header{"X-Original-Url": {"/admin"}}, 403},
		{"X-Rewrite-URL", "POST", "/v1/items", http.Header{"X-Rewrite-Url": {"/v1/items"}}, 403},
	}
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName[h2], func(t *testing.T) {
			c := newConformance(t, cfg, http.HandlerFunc(echoProto), true)
			client := c.client(t, h2)
			want := 0
			for _, tc := range cases {
				req, _ := http.NewRequest(tc.method, "https://api.example.com"+tc.path, nil)
				for k, v := range tc.header {
					req.Header[k] = v
				}
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if tc.status == 200 {
					want++
					res.Body.Close()
					if res.StatusCode != 200 {
						t.Errorf("%s: %d, want 200", tc.name, res.StatusCode)
					}
					continue
				}
				checkRefusal(t, tc.name, res, 403, "http_request_denied", reasonOverride)
			}
			if got := len(c.log.paths()); got != want {
				t.Fatalf("upstream saw %d requests, want %d", got, want)
			}
		})
	}
}

func TestThreatOverrideHeadersPlainHTTP(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "mirror.example.org", Methods: []string{"GET"}, Paths: []string{"/debian/"}, PlainHTTP: true}}}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), true)
	var seen atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen.Add(1) }))
	t.Cleanup(up.Close)
	upURL, _ := url.Parse(up.URL)
	c.proxy.PlainTransport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upURL.Host)
	}
	client := c.client(t, false)
	for name, header := range map[string]http.Header{
		"override to DELETE": {"X-Http-Method-Override": {"DELETE"}},
		"X-Original-URL":     {"X-Original-Url": {"/private/"}},
	} {
		req, _ := http.NewRequest("GET", "http://mirror.example.org/debian/Release", nil)
		for k, v := range header {
			req.Header[k] = v
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		checkRefusal(t, name, res, 403, "http_request_denied", reasonOverride)
	}
	req, _ := http.NewRequest("GET", "http://mirror.example.org/debian/Release", nil)
	req.Header.Set("X-HTTP-Method-Override", "GET")
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || seen.Load() != 1 {
		t.Fatalf("allowed override: %d, upstream saw %d", res.StatusCode, seen.Load())
	}
}

func TestThreatOverrideHeadersWebSocket(t *testing.T) {
	rules := []api.HTTPSRule{{Host: "ws.example.com", Methods: []string{"GET", "POST", WebSocketMethod}, Paths: []string{"/"}}}
	h := newWSHarness(t, Config{Rules: rules}, echoUpgrade(nil))
	for _, extra := range []string{"X-HTTP-Method-Override: GET\r\n", "X-Original-URL: /ws\r\n"} {
		if status, _, _ := h.upgrade(t, "ws.example.com", handshake("ws.example.com", "/ws", extra)); status != 403 {
			t.Errorf("%q: got %d want 403", extra, status)
		}
	}
	if status, _, _ := h.upgrade(t, "ws.example.com", handshake("ws.example.com", "/ws", "")); status != 101 {
		t.Fatalf("plain handshake: %d", status)
	}
}

// Class: protocol switch as a raw tunnel. Any Upgrade other than an allowed
// WebSocket handshake is refused before the server sees it, so an allowed
// endpoint cannot become an uninspected byte stream.
func TestThreatUpgradeIsNotATunnel(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET", "POST"}, Paths: []string{"/"}}}}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), false)
	for _, upgrade := range []string{"h2c", "TLS/1.2", "raw-tcp", "websocket"} {
		conn := c.tunnel(t, "api.example.com", "http/1.1")
		io.WriteString(conn, "GET / HTTP/1.1\r\nHost: api.example.com\r\nConnection: Upgrade\r\nUpgrade: "+upgrade+"\r\n\r\n")
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 403 {
			t.Errorf("Upgrade: %s: %d", upgrade, res.StatusCode)
		}
	}
	if paths := c.log.paths(); len(paths) != 0 {
		t.Fatalf("upstream saw %v", paths)
	}
}

// Class: special-use addresses. Addresses that are not ordinary public
// unicast, including IPv6 forms that carry or translate to an IPv4 address,
// are refused; the well-known NAT64 prefix is judged by its IPv4 address.
func TestThreatSpecialUseAddresses(t *testing.T) {
	for _, s := range []string{
		"240.0.0.1", "255.255.255.255", "192.88.99.1", "224.0.0.1", "192.0.0.9",
		"::", "::a00:1", "::808:808", "fec0::1", "5f00::1", "100::1", "3fff::1",
		"2001::1", "2001:0:4136:e378:8000:63bf:3fff:fdd2", "2001:2::1", "2001:10::1", "2001:20::1",
		"2002:a00:1::1", "2002:808:808::1", "64:ff9b:1::808:808",
		"64:ff9b::a00:1", "64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b::6440:1",
	} {
		if PublicIP(net.ParseIP(s)) {
			t.Error("special-use address accepted:", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111", "64:ff9b::808:808"} {
		if !PublicIP(net.ParseIP(s)) {
			t.Error("public address refused:", s)
		}
	}
}

// Class: refusals name no internals. A refused request never echoes the
// host, path or headers it carried, so a refusal is not a reflection channel.
func TestThreatRefusalsDoNotReflect(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/v1/"}}}}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), false)
	req, _ := http.NewRequest("POST", "https://api.example.com"+refusalMarker, strings.NewReader(refusalMarker))
	req.Header.Set("X-Original-URL", refusalMarker)
	res, err := c.client(t, false).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	checkRefusal(t, "reflection", res, 403, "http_request_denied", reasonOverride)
}
