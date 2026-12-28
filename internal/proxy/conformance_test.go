package proxy

// Protocol conformance: real clients (net/http over HTTP/1.1 and HTTP/2, a
// gRPC client, raw HTTP/1.1 bytes) drive the proxy against real servers, one
// test per row of the protocol table in docs/egress-protocols.md. When a row
// changes, its test changes in the same commit.

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// upstreamLog records what the server behind the proxy received.
type upstreamLog struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (l *upstreamLog) add(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, r.Clone(context.Background()))
}

func (l *upstreamLog) paths() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, r := range l.requests {
		out = append(out, r.URL.Path)
	}
	return out
}

func (l *upstreamLog) last() *http.Request {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.requests) == 0 {
		return nil
	}
	return l.requests[len(l.requests)-1]
}

type conformance struct {
	proxy    *Server
	proxyURL *url.URL
	ca       *x509.CertPool
	log      *upstreamLog
}

// newConformance starts a TLS upstream (HTTP/2 offered when upstreamH2) and
// a proxy whose every upstream connection goes to it.
func newConformance(t *testing.T, cfg Config, upstream http.Handler, upstreamH2 bool) *conformance {
	t.Helper()
	log := &upstreamLog{}
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r)
		upstream.ServeHTTP(w, r)
	}))
	up.EnableHTTP2 = upstreamH2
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
	t.Cleanup(p.Transport.CloseIdleConnections)
	t.Cleanup(func() { p.upstreamHTTP2().CloseIdleConnections() })
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	proxyURL, _ := url.Parse(server.URL)
	ca := x509.NewCertPool()
	ca.AppendCertsFromPEM(cert)
	return &conformance{proxy: p, proxyURL: proxyURL, ca: ca, log: log}
}

// client returns an HTTP client that uses the proxy and speaks only HTTP/2
// (h2) or only HTTP/1.1 to it. It never follows redirects.
func (c *conformance) client(t *testing.T, h2 bool) *http.Client {
	t.Helper()
	tr := &http.Transport{Proxy: http.ProxyURL(c.proxyURL), TLSClientConfig: &tls.Config{RootCAs: c.ca}}
	if h2 {
		tr.ForceAttemptHTTP2 = true
		tr.TLSClientConfig.NextProtos = []string{"h2"}
	} else {
		tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// tunnel opens a CONNECT tunnel and TLS to host, offering only nextProto.
func (c *conformance) tunnel(t *testing.T, host, nextProto string) *tls.Conn {
	t.Helper()
	raw, err := net.Dial("tcp", c.proxyURL.Host)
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
	conn := tls.Client(bufferedConn{raw, br}, &tls.Config{RootCAs: c.ca, ServerName: host, NextProtos: []string{nextProto}})
	if err := conn.Handshake(); err != nil {
		t.Fatal(err)
	}
	return conn
}

var protocolName = map[bool]string{false: "http1", true: "http2"}

func echoProto(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.Proto) }

// Row: HTTPS over HTTP/1.1 and HTTP/2. The client's protocol choice reaches
// the server: HTTP/2 in, HTTP/2 out when the server offers it; HTTP/1.1 in
// stays HTTP/1.1.
func TestConformanceHTTPVersions(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}}
	for _, clientH2 := range []bool{false, true} {
		for _, upstreamH2 := range []bool{false, true} {
			t.Run("client-"+protocolName[clientH2]+"/server-"+protocolName[upstreamH2], func(t *testing.T) {
				c := newConformance(t, cfg, http.HandlerFunc(echoProto), upstreamH2)
				res, err := c.client(t, clientH2).Get("https://api.example.com/v1/models")
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(res.Body)
				res.Body.Close()
				want := "HTTP/1.1"
				if clientH2 && upstreamH2 {
					want = "HTTP/2.0"
				}
				if res.StatusCode != 200 || string(body) != want || res.ProtoMajor != map[bool]int{false: 1, true: 2}[clientH2] {
					t.Fatalf("status %d client %s upstream saw %q, want %q", res.StatusCode, res.Proto, body, want)
				}
			})
		}
	}
}

// Row: host, method and path rules apply the same way on both protocols, and
// a destination with no rule is refused at CONNECT.
func TestConformanceRules(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/v1/"}}}}
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName[h2], func(t *testing.T) {
			c := newConformance(t, cfg, http.HandlerFunc(echoProto), true)
			client := c.client(t, h2)
			for _, tc := range []struct {
				method, url string
				status      int
			}{
				{"GET", "https://api.example.com/v1/models", 200},
				{"POST", "https://api.example.com/v1/models", 403},
				{"GET", "https://api.example.com/admin", 403},
				{"GET", "https://api.example.com/v1/../admin", 403},
			} {
				req, _ := http.NewRequest(tc.method, tc.url, nil)
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				res.Body.Close()
				if res.StatusCode != tc.status {
					t.Errorf("%s %s: %d, want %d", tc.method, tc.url, res.StatusCode, tc.status)
				}
			}
			if res, err := client.Get("https://other.example.com/"); err == nil {
				res.Body.Close()
				t.Fatal("destination without a rule was reached")
			}
			if strings.Join(c.log.paths(), ",") != "/v1/models" {
				t.Fatalf("upstream saw %v", c.log.paths())
			}
		})
	}
}

// grpcClient connects through the proxy with a CONNECT tunnel, as gRPC does
// with HTTPS_PROXY, and trusts the proxy's CA.
func (c *conformance) grpcClient(t *testing.T, host string) *grpc.ClientConn {
	t.Helper()
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", c.proxyURL.Host)
		if err != nil {
			return nil, err
		}
		io.WriteString(raw, "CONNECT "+host+":443 HTTP/1.1\r\nHost: "+host+":443\r\n\r\n")
		br := bufio.NewReader(raw)
		res, err := http.ReadResponse(br, nil)
		if err != nil || res.StatusCode != 200 {
			raw.Close()
			return nil, io.ErrUnexpectedEOF
		}
		return bufferedConn{raw, br}, nil
	}
	conn, err := grpc.NewClient("passthrough:///"+host+":443",
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: c.ca, ServerName: host})),
		grpc.WithContextDialer(dial), grpc.WithNoProxy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// Row: gRPC. A rule names the method by its HTTP path; unary and server
// streaming calls work, and the status in the trailers reaches the client.
func TestConformanceGRPC(t *testing.T) {
	healthServer := health.NewServer()
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	grpcServer := grpc.NewServer()
	healthpb.RegisterHealthServer(grpcServer, healthServer)
	t.Cleanup(grpcServer.Stop)
	cfg := Config{Rules: []api.HTTPSRule{{Host: "grpc.example.com", Methods: []string{"POST"}, Paths: []string{"/grpc.health.v1.Health/Check", "/grpc.health.v1.Health/Watch"}}}}
	c := newConformance(t, cfg, grpcServer, true)
	client := healthpb.NewHealthClient(c.grpcClient(t, "grpc.example.com"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := client.Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil || res.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("unary call: %v %v", res, err)
	}
	if te := c.log.last().Header.Get("Te"); te != "trailers" {
		t.Fatalf("upstream saw te %q, want trailers", te)
	}
	_, err = client.Check(ctx, &healthpb.HealthCheckRequest{Service: "unknown"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("status from trailers: got %v, want NotFound", err)
	}

	stream, err := client.Watch(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := stream.Recv(); err != nil || msg.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("server stream: %v %v", msg, err)
	}
}

// Row: gRPC method rules. A method outside the rule is refused before it
// reaches the server.
func TestConformanceGRPCMethodRule(t *testing.T) {
	grpcServer := grpc.NewServer()
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(grpcServer, healthServer)
	t.Cleanup(grpcServer.Stop)
	cfg := Config{Rules: []api.HTTPSRule{{Host: "grpc.example.com", Methods: []string{"POST"}, Paths: []string{"/grpc.health.v1.Health/Check"}}}}
	c := newConformance(t, cfg, grpcServer, true)
	client := healthpb.NewHealthClient(c.grpcClient(t, "grpc.example.com"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.Watch(ctx, &healthpb.HealthCheckRequest{})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("method outside the rule: got %v, want PermissionDenied", err)
	}
	if len(c.log.paths()) != 0 {
		t.Fatalf("upstream saw %v", c.log.paths())
	}
}

// Row: trailers on plain HTTP/2 responses reach an HTTP/2 client.
func TestConformanceHTTP2Trailers(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}}
	c := newConformance(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-Checksum")
		io.WriteString(w, "body")
		w.Header().Set("X-Checksum", "abc")
	}), true)
	res, err := c.client(t, true).Get("https://api.example.com/file")
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(res.Body)
	res.Body.Close()
	if got := res.Trailer.Get("X-Checksum"); got != "abc" {
		t.Fatalf("trailer %q", got)
	}
}

// Row: server-sent events and other streamed responses are delivered as they
// arrive, on both protocols.
func TestConformanceStreaming(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"POST"}, Paths: []string{"/v1/messages"}}}}
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName[h2], func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			c := newConformance(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: first\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}), true)
			res, err := c.client(t, h2).Post("https://api.example.com/v1/messages", "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			got := make(chan string, 1)
			go func() {
				line, _ := bufio.NewReader(res.Body).ReadString('\n')
				got <- line
			}()
			select {
			case line := <-got:
				if line != "data: first\n" {
					t.Fatalf("first event %q", line)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("streamed event was buffered")
			}
		})
	}
}

// Row: HTTP/3 over QUIC. The proxy is the only way out and UDP has no route,
// so Alt-Svc (which invites clients to try HTTP/3 elsewhere) never reaches the
// client.
func TestConformanceAltSvcRemoved(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}}
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName[h2], func(t *testing.T) {
			c := newConformance(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Alt-Svc", `h3=":443"; ma=86400`)
				io.WriteString(w, "ok")
			}), true)
			res, err := c.client(t, h2).Get("https://api.example.com/")
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 200 || res.Header.Get("Alt-Svc") != "" {
				t.Fatalf("status %d Alt-Svc %q", res.StatusCode, res.Header.Get("Alt-Svc"))
			}
		})
	}
}

// Row: an HTTP/2 request whose authority differs from the tunnel's host is
// refused.
func TestConformanceHTTP2Authority(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{
		{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/"}},
		{Host: "other.example.com", Methods: []string{"GET"}, Paths: []string{"/"}},
	}}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), true)
	req, _ := http.NewRequest("GET", "https://api.example.com/", nil)
	req.Host = "other.example.com"
	res, err := c.client(t, true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 403 || len(c.log.paths()) != 0 {
		t.Fatalf("status %d upstream saw %v", res.StatusCode, c.log.paths())
	}
}

// Row: WebSocket over HTTP/2 (RFC 8441). The proxy's HTTP/2 SETTINGS never
// enable extended CONNECT, so clients open WebSockets over HTTP/1.1, the path
// with the WebSocket gate.
func TestConformanceNoHTTP2WebSockets(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET", WebSocketMethod}, Paths: []string{"/"}}}}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), true)
	conn := c.tunnel(t, "api.example.com", "h2")
	if conn.ConnectionState().NegotiatedProtocol != "h2" {
		t.Fatalf("negotiated %q", conn.ConnectionState().NegotiatedProtocol)
	}
	io.WriteString(conn, http2.ClientPreface)
	framer := http2.NewFramer(conn, conn)
	if err := framer.WriteSettings(); err != nil {
		t.Fatal(err)
	}
	frame, err := framer.ReadFrame()
	if err != nil {
		t.Fatal(err)
	}
	settings, ok := frame.(*http2.SettingsFrame)
	if !ok || settings.IsAck() {
		t.Fatalf("first frame %v", frame)
	}
	if v, ok := settings.Value(http2.SettingEnableConnectProtocol); ok && v != 0 {
		t.Fatal("proxy enables extended CONNECT (RFC 8441)")
	}
}

// Row: plain http:// through the proxy is refused (CONNECT only).
func TestConformancePlainHTTPRefused(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/"}}}}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), true)
	res, err := c.client(t, false).Get("http://api.example.com/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed || len(c.log.paths()) != 0 {
		t.Fatalf("status %d upstream saw %v", res.StatusCode, c.log.paths())
	}
}

// Row: plain http:// for a host whose rule sets plainHTTP. The request is
// checked against the same rule, written afresh to port 80, and the rule
// still covers HTTPS; other hosts keep the 405.
func TestConformancePlainHTTPOptIn(t *testing.T) {
	cfg := Config{Rules: []api.HTTPSRule{
		{Host: "mirror.example.org", Methods: []string{"GET"}, Paths: []string{"/debian/"}, PlainHTTP: true},
		{Host: "api.example.com", Methods: []string{"GET"}, Paths: []string{"/"}},
	}}
	c := newConformance(t, cfg, http.HandlerFunc(echoProto), true)
	plain := &upstreamLog{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plain.add(r)
		io.WriteString(w, "plain "+r.Host)
	}))
	t.Cleanup(up.Close)
	upURL, _ := url.Parse(up.URL)
	c.proxy.PlainTransport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "mirror.example.org:80" {
			t.Errorf("plain dial %s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, upURL.Host)
	}
	client := c.client(t, false)
	res, err := client.Get("http://mirror.example.org/debian/Release")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "plain mirror.example.org" {
		t.Fatalf("allowed http://: %d %q", res.StatusCode, body)
	}
	res, err = client.Get("http://mirror.example.org/other")
	if err != nil {
		t.Fatal(err)
	}
	checkRefusal(t, "plain path", res, 403, "http_request_denied", reasonPath)
	res, err = client.Get("http://api.example.com/")
	if err != nil {
		t.Fatal(err)
	}
	checkRefusal(t, "no opt-in", res, 405, "http_request_error", reasonConnect)
	if got := plain.paths(); len(got) != 1 || got[0] != "/debian/Release" {
		t.Fatalf("plain upstream saw %v", got)
	}
	// The same rule still allows HTTPS, through the inspected tunnel.
	res, err = client.Get("https://mirror.example.org/debian/Release")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || len(c.log.paths()) != 1 {
		t.Fatalf("https with a plain rule: %d, TLS upstream saw %v", res.StatusCode, c.log.paths())
	}
}

// Row: request smuggling and desync. Raw HTTP/1.1 inside the tunnel tries to
// get a second request, or a request the rules would refuse, to the server.
// The proxy parses one request per tunnel and writes it afresh upstream, so
// the server sees at most one request and never the smuggled path.
func TestConformanceSmuggling(t *testing.T) {
	const host = "api.example.com"
	const smuggled = "GET /smuggled HTTP/1.1\r\nHost: " + host + "\r\n\r\n"
	cases := map[string]string{
		"pipelined":             "GET / HTTP/1.1\r\nHost: " + host + "\r\n\r\n" + smuggled,
		"cl-te":                 "POST / HTTP/1.1\r\nHost: " + host + "\r\nContent-Length: 6\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n" + smuggled,
		"te-cl":                 "POST / HTTP/1.1\r\nHost: " + host + "\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n2a\r\n" + smuggled + "\r\n0\r\n\r\n",
		"te-obfuscated":         "POST / HTTP/1.1\r\nHost: " + host + "\r\nContent-Length: 4\r\nTransfer-Encoding: xchunked\r\n\r\nabcd" + smuggled,
		"te-space-before-colon": "POST / HTTP/1.1\r\nHost: " + host + "\r\nTransfer-Encoding : chunked\r\nContent-Length: 0\r\n\r\n" + smuggled,
		"te-twice":              "POST / HTTP/1.1\r\nHost: " + host + "\r\nTransfer-Encoding: chunked\r\nTransfer-Encoding: identity\r\n\r\n0\r\n\r\n" + smuggled,
		"cl-twice":              "POST / HTTP/1.1\r\nHost: " + host + "\r\nContent-Length: 0\r\nContent-Length: 44\r\n\r\n" + smuggled,
		"bare-lf":               "GET / HTTP/1.1\nHost: " + host + "\n\nGET /smuggled HTTP/1.1\nHost: " + host + "\n\n",
		"obs-fold":              "GET / HTTP/1.1\r\nHost: " + host + "\r\nX-A: a\r\n b\r\n\r\n" + smuggled,
		"absolute-form":         "GET https://other.example.com/smuggled HTTP/1.1\r\nHost: " + host + "\r\n\r\n",
		"host-mismatch":         "GET /smuggled HTTP/1.1\r\nHost: other.example.com\r\n\r\n",
		"encoded-dots":          "GET /%2e%2e/smuggled HTTP/1.1\r\nHost: " + host + "\r\n\r\n",
		"connect-in-tunnel":     "CONNECT other.example.com:443 HTTP/1.1\r\nHost: other.example.com:443\r\n\r\n",
		"h2c-upgrade":           "GET /smuggled HTTP/1.1\r\nHost: " + host + "\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAoAAAAAIAAAAA\r\n\r\n",
	}
	cfg := Config{Rules: []api.HTTPSRule{{Host: host, Methods: []string{"GET", "POST"}, Paths: []string{"/"}}}}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			c := newConformance(t, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				io.WriteString(w, "ok")
			}), true)
			conn := c.tunnel(t, host, "http/1.1")
			io.WriteString(conn, payload)
			io.Copy(io.Discard, conn) // the proxy closes the tunnel after one answer
			paths := c.log.paths()
			if len(paths) > 1 {
				t.Fatalf("upstream saw %d requests: %v", len(paths), paths)
			}
			for _, p := range paths {
				if strings.Contains(p, "smuggled") {
					t.Fatalf("smuggled request reached the server: %v", paths)
				}
			}
		})
	}
}
