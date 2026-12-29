package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/apiproviders"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/credentials"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/download"
	"golang.org/x/net/http2"
)

type Config struct {
	VendorTelemetry           bool            `json:"vendorTelemetry,omitempty"`
	IndependentCodex          bool            `json:"independentCodex,omitempty"`
	Reader                    *ReaderRoute    `json:"reader,omitempty"`
	Rules                     []api.HTTPSRule `json:"rules"`
	PrivateHosts              []string        `json:"privateHosts,omitempty"`
	PrivateGitHubRepositories []string        `json:"privateGitHubRepositories,omitempty"`
	MuseSubscriptionGateway   bool            `json:"museSubscriptionGateway,omitempty"`
	BrokeredProviders         bool            `json:"brokeredProviders,omitempty"`
	// Platform floors (APC #106). Empty is inert; deny wins over allow and
	// over project rules. Ports empty keeps today's 443-only dial.
	Platform PlatformFloors `json:"platform,omitempty"`
	// Approvals turns on the approvals document (approvals.go): broad rules
	// and exact approvals a person added on top of Rules.
	Approvals bool `json:"approvals,omitempty"`
}

var dnsHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

func Validate(c Config) error {
	if err := c.Reader.Validate(); err != nil {
		return err
	}
	if err := ValidatePlatformFloors(c.Platform); err != nil {
		return err
	}
	if err := ProjectRulesConflictWithDeny(c.Platform, c.Rules); err != nil {
		return err
	}
	if len(c.PrivateGitHubRepositories) > 16 {
		return errors.New("too many private GitHub repositories")
	}
	for _, repo := range c.PrivateGitHubRepositories {
		if _, err := GitHubRules(repo); err != nil {
			return err
		}
	}
	var reference []api.HTTPSRule
	own := 0
	for _, r := range c.Rules {
		if r.Source != "" {
			reference = append(reference, r)
		} else {
			own++
		}
	}
	if len(c.Rules) == 0 || own > 64 || len(reference) > MaxReferenceRules {
		return errors.New("between one and 64 HTTPS rules required")
	}
	if err := validateReference(reference); err != nil {
		return err
	}
	for _, r := range c.Rules {
		if r.Source != "" {
			continue // validateReference
		}
		if err := validateRuleHost(r.Host); err != nil {
			return err
		}
		if len(r.Methods) == 0 || len(r.Paths) == 0 {
			return errors.New("HTTPS rule requires methods and path prefixes")
		}
		for _, m := range r.Methods {
			switch m {
			case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", WebSocketMethod:
			default:
				return errors.New("unsupported HTTPS method")
			}
		}
		for _, p := range r.Paths {
			if err := validateRulePath(p); err != nil {
				return err
			}
		}
		if err := validatePlainRule(c, r); err != nil {
			return err
		}
	}
	return nil
}

// pathSafe refuses paths an upstream might read as another path.
func pathSafe(path string) bool {
	if strings.ContainsAny(path, "\\\x00") || strings.Contains(path, "//") {
		return false
	}
	for _, seg := range strings.Split(path, "/") {
		// Some upstreams drop ";parameters" before resolving dot segments, so
		// "..;x" must count as "..".
		seg, _, _ = strings.Cut(seg, ";")
		if seg == ".." || seg == "." {
			return false
		}
	}
	return true
}

func Allowed(c Config, host, method, path string) bool {
	// WEBSOCKET is a rule marker, never a request method (websocket.go).
	if method == WebSocketMethod || !pathSafe(path) {
		return false
	}
	// Platform deny, then platform allow, then project rules (APC #106).
	if PlatformDenied(c.Platform, host) {
		return false
	}
	if PlatformAllowed(c.Platform, host) {
		return true
	}
	if vendorTelemetryEndpoint(host, path) {
		return c.VendorTelemetry && method == "POST"
	}
	for _, r := range c.Rules {
		if !hostMatches(r.Host, host) {
			continue
		}
		ok := false
		for _, m := range r.Methods {
			if m == method {
				ok = true
			}
		}
		if !ok {
			continue
		}
		for _, p := range r.Paths {
			if pathMatches(p, path) {
				return true
			}
		}
	}
	return false
}
func GenerateCA() ([]byte, []byte, error) {
	key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return nil, nil, e
	}
	serial, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if e != nil {
		return nil, nil, e
	}
	cert := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "Agent project inspection CA"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, e := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if e != nil {
		return nil, nil, e
	}
	raw, e := x509.MarshalPKCS8PrivateKey(key)
	if e != nil {
		return nil, nil, e
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}), nil
}

type Server struct {
	health          *runtimeHealth
	Config          Config
	CA              *x509.Certificate
	Key             any
	ReaderTransport *http.Transport
	Transport       *http.Transport
	// PlainTransport carries http:// requests a PlainHTTP rule allows
	// (plain_http.go): port 80, public addresses, no keep-alive.
	PlainTransport *http.Transport
	plainHosts     []string
	// Credentials resolves the secrets the proxy injects (credentials.go).
	Credentials    credentials.Provider
	ProviderGrants func() ([]byte, error)
	// BrokeredList returns the project's opted-in brokered providers (brokered.go).
	BrokeredList func() ([]byte, error)
	// APIProviders returns the proxy's API provider document and APIKey one
	// endpoint's real key (api_providers.go).
	APIProviders func() ([]byte, error)
	APIKey       func(id string) ([]byte, error)
	// GitHubPolicy and GitHubAccess return the project's GitHub policy and
	// access lease (github_broker.go). Nil or empty policy: brokering off.
	GitHubPolicy func() ([]byte, error)
	GitHubAccess func() ([]byte, error)
	// Approvals returns the approvals document (approvals.go). Used only when
	// Config.Approvals is set.
	Approvals    func() ([]byte, error)
	approvalsSum [32]byte
	approvalsDoc *Approvals
	// refusals are the approvable requests refused in Ask mode (refusals.go).
	refusals *refusalBook
	// Audit receives GitHub audit records; nil uses the default logger.
	Audit *slog.Logger
	// GrantTransport carries one-time download grants (download_grants.go).
	GrantTransport *http.Transport
	grants         *grantBook
	github         *githubBook
	slots          chan struct{}
	webSockets     chan struct{}
	// webSocketLifetime caps each WebSocket (websocket.go).
	webSocketLifetime time.Duration
	mu                sync.Mutex
	certs             map[string]tls.Certificate
	// http2Transport is Transport with HTTP/2 offered upstream, built on first
	// use (upstreamHTTP2).
	http2Once      sync.Once
	http2Transport *http.Transport
}

func New(c Config, cert, key []byte) (*Server, error) {
	if e := Validate(c); e != nil {
		return nil, e
	}
	pair, e := tls.X509KeyPair(cert, key)
	if e != nil {
		return nil, e
	}
	ca, e := x509.ParseCertificate(pair.Certificate[0])
	if e != nil {
		return nil, e
	}
	if !ca.IsCA || time.Now().After(ca.NotAfter) {
		return nil, errors.New("valid inspection CA required")
	}
	s := &Server{Config: c, CA: ca, Key: pair.PrivateKey, slots: make(chan struct{}, 32), webSockets: make(chan struct{}, maxWebSockets), webSocketLifetime: webSocketLifetime, certs: map[string]tls.Certificate{}, ReaderTransport: readerTransport()}
	s.grants = newGrantBook()
	s.refusals = newRefusalBook()
	s.github = newGitHubBook()
	s.GrantTransport = newGrantTransport(s.dialPublic)
	s.PlainTransport = newPlainTransport(s.dialPlain)
	s.plainHosts = PlainHosts(c.Rules)
	s.Transport = &http.Transport{Proxy: nil, DialContext: s.dial, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 32, ForceAttemptHTTP2: false}
	return s, nil
}

// deniedPrefixes are special-use ranges (IANA registries) that IsGlobalUnicast
// still counts as global: shared, benchmarking, documentation and reserved
// space, and IPv6 forms that carry or translate to an IPv4 address (6to4,
// Teredo, IPv4-compatible, local-use NAT64), where the real destination is
// not the address the proxy checked.
var deniedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"), netip.MustParsePrefix("2001:2::/48"), netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"), netip.MustParsePrefix("5f00::/16"), netip.MustParsePrefix("fec0::/10"),
}

// nat64 is the well-known NAT64 prefix (RFC 6052): the last 32 bits are the
// IPv4 address the translator reaches, so that address is what gets checked.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

func PublicIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	if nat64.Contains(a) {
		b := a.As16()
		a = netip.AddrFrom4([4]byte(b[12:]))
	}
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range deniedPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
func (s *Server) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, e := net.SplitHostPort(address)
	if e != nil || !PlatformPortAllowed(s.Config.Platform, port) {
		return nil, errors.New("TLS port outside the platform port floor")
	}
	if PlatformDenied(s.Config.Platform, host) {
		return nil, errors.New("host denied by platform floor")
	}
	private := false
	for _, h := range s.Config.PrivateHosts {
		if h == host {
			private = true
		}
	}
	ips, e := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if e != nil || len(ips) == 0 {
		return nil, errors.New("upstream resolution failed")
	}
	// An API provider's key goes only to public addresses, whatever other
	// exception names the host.
	if private && s.apiProviderHost(host) {
		private = false
	}
	if !private {
		for _, ip := range ips {
			if !PublicIP(ip) {
				return nil, errors.New("upstream resolves to a prohibited address")
			}
		}
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
}
func (s *Server) certificate(host string) (tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.certs[host]; ok && c.Leaf != nil && time.Now().Add(time.Minute).Before(c.Leaf.NotAfter) {
		return c, nil
	}
	key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return tls.Certificate{}, e
	}
	serial, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if e != nil {
		return tls.Certificate{}, e
	}
	until := time.Now().Add(24 * time.Hour)
	if s.CA.NotAfter.Before(until) {
		until = s.CA.NotAfter
	}
	cert := &x509.Certificate{SerialNumber: serial, DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Minute), NotAfter: until, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, e := x509.CreateCertificate(rand.Reader, cert, s.CA, &key.PublicKey, s.Key)
	if e != nil {
		return tls.Certificate{}, e
	}
	leaf, e := x509.ParseCertificate(der)
	if e != nil {
		return tls.Certificate{}, e
	}
	c := tls.Certificate{Certificate: [][]byte{der, s.CA.Raw}, PrivateKey: key, Leaf: leaf}
	// A wildcard rule admits any number of names, so the cache is bounded:
	// when full, expired entries go first, then the whole cache (a miss only
	// costs a new leaf).
	if len(s.certs) >= maxCachedCerts {
		for name, cached := range s.certs {
			if cached.Leaf == nil || !time.Now().Add(time.Minute).Before(cached.Leaf.NotAfter) {
				delete(s.certs, name)
			}
		}
		if len(s.certs) >= maxCachedCerts {
			clear(s.certs)
		}
	}
	s.certs[host] = c
	return c, nil
}

// maxCachedCerts bounds the per-proxy leaf certificate cache.
const maxCachedCerts = 256

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// upstreamHTTP2 returns the transport for requests that reached the proxy over
// HTTP/2. It is a copy of Transport (same dialer, address checks and TLS
// settings) that also offers h2 to the server, so gRPC and other HTTP/2-only
// APIs work; a server that answers only HTTP/1.1 still gets HTTP/1.1. Requests
// that arrive over HTTP/1.1 keep using Transport and stay HTTP/1.1 upstream.
func (s *Server) upstreamHTTP2() *http.Transport {
	s.http2Once.Do(func() {
		t := s.Transport.Clone()
		t.ForceAttemptHTTP2 = true
		s.http2Transport = t
	})
	return s.http2Transport
}

func dropHopHeaders(h http.Header) {
	for _, v := range strings.Split(h.Get("Connection"), ",") {
		h.Del(strings.TrimSpace(v))
	}
	for _, k := range []string{"Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}

// dropResponseHopHeaders also removes Alt-Svc. The proxy is the only way out
// of the sandbox, so an alternative service (most often HTTP/3 over QUIC on
// UDP) is unreachable; without the hint, clients don't try it and wait for the
// fallback.
func dropResponseHopHeaders(h http.Header) {
	dropHopHeaders(h)
	h.Del("Alt-Svc")
}

// keepsTrailers reports whether an HTTP/2 request asked for trailers ("te:
// trailers", the only TE value HTTP/2 allows). gRPC sends it, and servers
// refuse gRPC calls without it.
func keepsTrailers(h http.Header) bool {
	for _, v := range h.Values("Te") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "trailers") {
				return true
			}
		}
	}
	return false
}
func readRequest(reader *bufio.Reader) (*http.Request, error) {
	header := make([]byte, 0, 4096)
	for {
		line, e := reader.ReadSlice('\n')
		if e != nil {
			return nil, e
		}
		if len(header)+len(line) > 32<<10 {
			return nil, errors.New("request headers too large")
		}
		header = append(header, line...)
		if bytes.Equal(line, []byte("\r\n")) || bytes.Equal(line, []byte("\n")) {
			break
		}
	}
	return http.ReadRequest(bufio.NewReader(io.MultiReader(bytes.NewReader(header), reader)))
}

// failureKind intentionally excludes error text: transport errors can contain URLs.
func failureKind(err error) string {
	if errors.Is(err, io.EOF) {
		return "eof"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return "unexpected_eof"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns"
	}
	var network net.Error
	if errors.As(err, &network) && network.Timeout() {
		return "timeout"
	}
	if strings.HasPrefix(err.Error(), "http: ContentLength=") {
		return "body_length"
	}
	return "transport"
}
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.runtimeReady() {
		countRequest(r.Context(), "recovery", 503)
		httpRefusal(w, 503, "proxy recovery required", reasonRecovery)
		return
	}
	// http:// to a host a PlainHTTP rule names; anything else must CONNECT.
	if r.Method != "CONNECT" && r.URL.Scheme == "http" && slices.Contains(s.plainHosts, r.URL.Hostname()) {
		s.servePlain(w, r)
		return
	}
	if r.Method != "CONNECT" {
		countRequest(r.Context(), "bad_request", 405)
		httpRefusal(w, 405, "CONNECT required", reasonConnect)
		return
	}
	host, port, e := net.SplitHostPort(r.Host)
	if e != nil || !PlatformPortAllowed(s.Config.Platform, port) || host != strings.ToLower(host) || PlatformDenied(s.Config.Platform, host) {
		countRequest(r.Context(), "destination_denied", 403)
		httpRefusal(w, 403, "destination denied", s.connectRefusal(host, port, e))
		return
	}
	if !PlatformAllowed(s.Config.Platform, host) && !s.inRules(host) && !s.grants.hostLive(host) && s.brokeredProvider(host) == "" && !s.githubHostLive(host) && !s.apiProviderHost(host) && !s.approvedHost(host) {
		s.noteTunnelRefusal(host, port)
		countRequest(r.Context(), "destination_denied", 403)
		httpRefusal(w, 403, "destination denied", s.connectRefusal(host, port, e))
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		if os.Getenv("APC_TRACE_PROXY_ROUTES") == "1" {
			slog.Info("operator proxy capacity diagnostic", "active_tunnels", len(s.slots))
		}
		countRequest(r.Context(), "busy", 503)
		httpRefusal(w, 503, "proxy busy", reasonBusy)
		return
	}
	cert, e := s.certificate(host)
	if e != nil {
		countRequest(r.Context(), "inspection_unavailable", 503)
		httpRefusal(w, 503, "inspection unavailable", reasonInspection)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		countRequest(r.Context(), "inspection_unavailable", 503)
		httpRefusal(w, 503, "inspection unavailable", reasonInspection)
		return
	}
	raw, rw, e := hj.Hijack()
	if e != nil {
		return
	}
	tunnelCtx, cancelTunnel := context.WithCancel(r.Context())
	defer cancelTunnel()
	if s.health != nil {
		stop := context.AfterFunc(s.health.ctx, cancelTunnel)
		defer stop()
	}
	r = r.WithContext(tunnelCtx)
	defer raw.Close()
	if s.health != nil {
		if !s.health.track(raw) {
			return
		}
		defer s.health.untrack(raw)
	}
	raw.SetDeadline(time.Now().Add(10 * time.Minute))
	if _, e = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); e != nil {
		return
	}
	if e = rw.Flush(); e != nil {
		return
	}
	conn := tls.Server(bufferedConn{raw, rw.Reader}, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}})
	if e = conn.HandshakeContext(r.Context()); e != nil {
		return
	}
	if conn.ConnectionState().NegotiatedProtocol == "h2" {
		s.serveHTTP2(r.Context(), conn, host)
		return
	}
	reader := bufio.NewReaderSize(conn, 32<<10)
	for {
		if !s.runtimeReady() {
			return
		}
		req, e := readRequest(reader)
		if e != nil {
			countRequest(r.Context(), "bad_request", 431)
			writeRefusal(conn, 431, "invalid or oversized request headers", reasonHeaders)
			return
		}
		req = req.WithContext(tunnelCtx)
		// A one-time download grant is served on its own path: exact URL, fixed
		// method and headers, no project credentials. A request that presents
		// a grant token never falls through to the project's rules.
		if req.Header.Get(download.TokenHeader) != "" {
			req.Body.Close()
			grant, why := s.grants.claim(host, req)
			if grant == nil {
				slog.Warn("download grant refused", "host", host, "reason", why)
				countRequest(r.Context(), "grant_refused", 403)
				writeRefusal(conn, 403, "download grant refused: "+why, reasonGrant)
				return
			}
			countRequest(r.Context(), "grant_served", 200)
			s.serveGrant(r.Context(), conn, raw, host, grant)
			return
		}
		// A WebSocket handshake has its own gate (websocket.go): an explicit
		// WEBSOCKET rule, no credentials, a lifetime cap.
		traceRequestRoute(host, req)
		if req.Header.Get("Upgrade") != "" {
			s.serveWebSocket(tunnelCtx, conn, raw, reader, host, req)
			return
		}
		// Reject alternate authorities and escaped paths. HTTP/2 is inspected on its own path.
		if s.requestMalformed(host, req) {
			traceRequestStatus(host, req, 403)
			req.Body.Close()
			countRequest(r.Context(), "request_denied", 403)
			writeRefusal(conn, 403, "request denied", reasonMalformed)
			return
		}
		if s.requestOverrideRefused(host, req) {
			traceRequestStatus(host, req, 403)
			req.Body.Close()
			countRequest(r.Context(), "request_denied", 403)
			writeRefusal(conn, 403, "request denied", reasonOverride)
			return
		}
		if req.ContentLength > 128<<20 {
			req.Body.Close()
			countRequest(r.Context(), "too_large", 413)
			writeRefusal(conn, 413, "request too large", reasonTooLarge)
			return
		}
		req.Body = http.MaxBytesReader(nil, req.Body, 128<<20)
		// A brokered GitHub request is decided by the GitHub policy alone;
		// any other request by the project's fixed rules.
		call, refused := s.prepareGitHub(r.Context(), host, req)
		if refused != nil {
			traceRequestStatus(host, req, refused.status)
			req.Body.Close()
			countRequest(r.Context(), "github_refused", refused.status)
			refused.writeTo(conn)
			return
		}
		// A request the rules refuse may still match an exact approval.
		denied := call == nil && s.requestDenied(host, req)
		exact := denied && s.exactApproved(host, req)
		if denied && !exact {
			traceRequestStatus(host, req, 403)
			s.noteRequestRefusal(host, req)
			req.Body.Close()
			countRequest(r.Context(), "request_denied", 403)
			writeRefusal(conn, 403, "request denied", s.requestRefusal(host, req))
			return
		}
		req.RequestURI = ""
		req.URL.Scheme = "https"
		req.URL.Host = host
		req.Host = host
		dropHopHeaders(req.Header)
		var apiKey []byte
		if call != nil {
			call.inject(req)
		} else if exact {
			keepExactHeaders(req)
		} else {
			if s.providerAuthorization(req) != nil {
				traceRequestStatus(host, req, 403)
				req.Body.Close()
				countRequest(r.Context(), "provider_denied", 403)
				writeRefusal(conn, 403, "provider grant expired, revoked or unavailable", reasonProviderGrant)
				return
			}
			if !githubGitReadAllowed(s.Config, req) {
				req.Body.Close()
				countRequest(r.Context(), "request_denied", 403)
				writeRefusal(conn, 403, "request denied", reasonGitRead)
				return
			}
			if e = s.githubCredentials(req); e != nil {
				req.Body.Close()
				countRequest(r.Context(), "credentials_unavailable", credentials.Status(e))
				writeRefusal(conn, credentials.Status(e), "GitHub repository authorization unavailable", reasonCredentials)
				return
			}
			if e = s.museCredentials(req); e != nil {
				req.Body.Close()
				countRequest(r.Context(), "credentials_unavailable", credentials.Status(e))
				writeRefusal(conn, credentials.Status(e), "Muse subscription authorization unavailable", reasonCredentials)
				return
			}
			if apiKey, e = s.apiProviderCredentials(req); e != nil {
				traceRequestStatus(host, req, credentials.Status(e))
				req.Body.Close()
				countRequest(r.Context(), "provider_denied", credentials.Status(e))
				writeRefusal(conn, credentials.Status(e), "API provider authorization unavailable", reasonCredentials)
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		req = req.WithContext(ctx)
		res, e := s.roundTrip(req, false)
		if e != nil {
			req.Body.Close()
			cancel()
			s.finishGitHub(call, 0, e)
			slog.Warn("proxy upstream request failed", "failure_kind", failureKind(e))
			countRequest(r.Context(), "upstream_error", 502)
			writeRefusal(conn, 502, "upstream unavailable", reasonUpstream)
			return
		}
		s.finishGitHub(call, res.StatusCode, nil)
		if apiKey != nil && scrubAPIResponse(res, apiKey) != nil {
			res.Body.Close()
			cancel()
			countRequest(r.Context(), "upstream_error", 502)
			writeRefusal(conn, 502, "API provider response could not be inspected", reasonResponseUninspected)
			return
		}
		traceRequestStatus(host, req, res.StatusCode)
		countRequest(r.Context(), "forwarded", res.StatusCode)
		dropResponseHopHeaders(res.Header)
		res.Close = true
		e = res.Write(conn)
		res.Body.Close()
		cancel()
		if e != nil || req.Close {
			return
		}
		return // One request per tunnel bounds connection lifetime and revocation delay.
	}
}
func (s *Server) requestDenied(host string, req *http.Request) bool {
	if s.requestMalformed(host, req) {
		return true
	}
	if PlatformDenied(s.Config.Platform, host) {
		return true
	}
	return !Allowed(s.Config, host, req.Method, req.URL.Path) && !s.brokeredAllowed(host, req.Method, req.URL.Path) && !s.apiProviderAllowed(host, req.Method, req.URL.Path) && !s.ruleApproved(host, req.Method, req.URL.Path)
}

// requestMalformed rejects alternate authorities, absolute targets, escaped
// paths and protocol upgrades before any policy looks at the request.
func (s *Server) requestMalformed(host string, req *http.Request) bool {
	return targetMalformed(host, req) || req.Header.Get("Upgrade") != ""
}

// targetMalformed rejects alternate authorities, absolute targets, CONNECT
// and escaped paths; WebSocket handshakes get the same check.
func targetMalformed(host string, req *http.Request) bool {
	reqHost := strings.TrimSuffix(req.Host, ":443")
	return reqHost != host || req.URL.IsAbs() || req.Method == "CONNECT" || strings.Contains(req.URL.EscapedPath(), "%")
}

// serveHTTP2 inspects each HTTP/2 stream. It is not an opaque tunnel.
func (s *Server) serveHTTP2(ctx context.Context, conn net.Conn, host string) {
	(&http2.Server{}).ServeConn(conn, &http2.ServeConnOpts{
		Context:    ctx,
		BaseConfig: &http.Server{MaxHeaderBytes: 32 << 10, ReadHeaderTimeout: 10 * time.Second},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if !s.runtimeReady() {
				countRequest(ctx, "recovery", 503)
				httpRefusal(w, 503, "proxy recovery required", reasonRecovery)
				return
			}
			if req.Header.Get(download.TokenHeader) != "" {
				countRequest(ctx, "grant_refused", 403)
				httpRefusal(w, http.StatusForbidden, "download grants are served over HTTP/1.1 only", reasonGrantHTTP2)
				return
			}
			traceRequestRoute(host, req)
			if s.requestMalformed(host, req) {
				traceRequestStatus(host, req, 403)
				countRequest(ctx, "request_denied", 403)
				httpRefusal(w, http.StatusForbidden, "request denied", reasonMalformed)
				return
			}
			if s.requestOverrideRefused(host, req) {
				traceRequestStatus(host, req, 403)
				countRequest(ctx, "request_denied", 403)
				httpRefusal(w, http.StatusForbidden, "request denied", reasonOverride)
				return
			}
			if req.ContentLength > 128<<20 {
				countRequest(ctx, "too_large", 413)
				httpRefusal(w, http.StatusRequestEntityTooLarge, "request too large", reasonTooLarge)
				return
			}
			req.Body = http.MaxBytesReader(w, req.Body, 128<<20)
			call, refused := s.prepareGitHub(req.Context(), host, req)
			if refused != nil {
				traceRequestStatus(host, req, refused.status)
				countRequest(ctx, "github_refused", refused.status)
				refused.writeHTTP(w)
				return
			}
			denied := call == nil && s.requestDenied(host, req)
			exact := denied && s.exactApproved(host, req)
			if denied && !exact {
				traceRequestStatus(host, req, 403)
				s.noteRequestRefusal(host, req)
				countRequest(ctx, "request_denied", 403)
				httpRefusal(w, http.StatusForbidden, "request denied", s.requestRefusal(host, req))
				return
			}
			forward := req.Clone(req.Context())
			forward.RequestURI = ""
			forward.URL.Scheme = "https"
			forward.URL.Host = host
			forward.Host = host
			dropHopHeaders(forward.Header)
			if keepsTrailers(req.Header) && !exact {
				forward.Header.Set("Te", "trailers")
			}
			var apiKey []byte
			if call != nil {
				call.inject(forward)
			} else if exact {
				keepExactHeaders(forward)
			} else {
				if s.providerAuthorization(forward) != nil {
					traceRequestStatus(host, req, 403)
					countRequest(ctx, "provider_denied", 403)
					httpRefusal(w, http.StatusForbidden, "provider grant expired, revoked or unavailable", reasonProviderGrant)
					return
				}
				if !githubGitReadAllowed(s.Config, forward) {
					countRequest(ctx, "request_denied", 403)
					httpRefusal(w, http.StatusForbidden, "request denied", reasonGitRead)
					return
				}
				if err := s.githubCredentials(forward); err != nil {
					countRequest(ctx, "credentials_unavailable", credentials.Status(err))
					httpRefusal(w, credentials.Status(err), "GitHub repository authorization unavailable", reasonCredentials)
					return
				}
				if err := s.museCredentials(forward); err != nil {
					countRequest(ctx, "credentials_unavailable", credentials.Status(err))
					httpRefusal(w, credentials.Status(err), "Muse subscription authorization unavailable", reasonCredentials)
					return
				}
				key, err := s.apiProviderCredentials(forward)
				apiKey = key
				if err != nil {
					traceRequestStatus(host, req, credentials.Status(err))
					countRequest(ctx, "provider_denied", credentials.Status(err))
					httpRefusal(w, credentials.Status(err), "API provider authorization unavailable", reasonCredentials)
					return
				}
			}
			callCtx, cancel := context.WithTimeout(req.Context(), 2*time.Minute)
			defer cancel()
			res, e := s.roundTrip(forward.WithContext(callCtx), true)
			if e != nil {
				s.finishGitHub(call, 0, e)
				slog.Warn("proxy upstream request failed", "failure_kind", failureKind(e))
				countRequest(ctx, "upstream_error", 502)
				httpRefusal(w, http.StatusBadGateway, "upstream unavailable", reasonUpstream)
				return
			}
			s.finishGitHub(call, res.StatusCode, nil)
			defer res.Body.Close()
			if apiKey != nil && scrubAPIResponse(res, apiKey) != nil {
				countRequest(ctx, "upstream_error", 502)
				httpRefusal(w, http.StatusBadGateway, "API provider response could not be inspected", reasonResponseUninspected)
				return
			}
			traceRequestStatus(host, req, res.StatusCode)
			countRequest(ctx, "forwarded", res.StatusCode)
			dropResponseHopHeaders(res.Header)
			for key, values := range res.Header {
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.WriteHeader(res.StatusCode)
			if _, err := io.Copy(flushingWriter{w}, io.LimitReader(res.Body, 128<<20)); err != nil {
				return
			}
			// Trailers are known once the body is read; gRPC carries its
			// status in them. A truncated body sends none.
			for key, values := range res.Trailer {
				for _, value := range values {
					w.Header().Add(http.TrailerPrefix+key, value)
				}
			}
		}),
	})
}

// flushingWriter delivers each inspected response chunk without waiting for EOF.
// This also makes downstream cancellation observable during an upstream stream.
type flushingWriter struct{ http.ResponseWriter }

func (w flushingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}

func Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	raw, e := os.ReadFile("/policy/policy.json")
	if e != nil {
		return e
	}
	var cfg Config
	if e = json.Unmarshal(raw, &cfg); e != nil {
		return e
	}
	cert, e := os.ReadFile("/tls/ca.crt")
	if e != nil {
		return e
	}
	key, e := os.ReadFile("/tls/ca.key")
	if e != nil {
		return e
	}
	s, e := New(cfg, cert, key)
	if e != nil {
		return e
	}
	s.Credentials = gatewayCredentials()
	s.ProviderGrants = gatewayProviderGrants
	s.BrokeredList = gatewayBrokeredProviders
	s.APIProviders = gatewayFile(apiproviders.DocumentKey)
	s.APIKey = gatewayAPIKey
	s.GitHubPolicy = gatewayFile(GitHubPolicyKey)
	s.GitHubAccess = gatewayFile(GitHubAccessKey)
	s.Approvals = gatewayFile(ApprovalsKey)
	guardMode := os.Getenv("APC_PROXY_RUNTIME_GUARD")
	if guardMode != "" && guardMode != "false" && guardMode != "true" {
		return errors.New("invalid proxy runtime guard setting")
	}
	if guardMode == "true" {
		s.health, e = newRuntimeHealth("/policy", "/tls", os.Getenv("APC_PROXY_STATE_DIR"))
		if e != nil {
			return e
		}
	}
	if s.health != nil {
		s.health.requireConfiguredInputs(cfg)
		s.health.pinned["/policy/policy.json"] = sha256.Sum256(raw)
		s.health.pinned["/tls/ca.crt"] = sha256.Sum256(cert)
		s.health.pinned["/tls/ca.key"] = sha256.Sum256(key)
	}
	if addr := os.Getenv(MetricsAddressEnv); addr != "" {
		if e = serveMetrics(ctx, addr); e != nil {
			return e
		}
	}
	// Tunnels (and WebSockets) inherit ctx, so shutting down Run ends them too.
	server := &http.Server{Addr: ":3128", Handler: s, BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10}
	control := &http.Server{Addr: ControlAddress, Handler: s.ControlHandler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 8 << 10}
	listener, err := net.Listen("tcp", ControlAddress)
	if err != nil {
		return errors.New("proxy control listener unavailable")
	}
	if s.health != nil {
		s.health.startControl()
		if !s.health.check() {
			_ = listener.Close()
			return s.health.quarantineError()
		}
	}
	go func() {
		defer func() {
			if s.health != nil && ctx.Err() == nil {
				s.health.stopControl()
			}
		}()
		_ = control.Serve(listener)
	}()
	if s.health != nil {
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if !s.runtimeReady() {
						_ = server.Close()
						_ = control.Close()
						return
					}
				}
			}
		}()
	}

	go func() { <-ctx.Done(); _ = server.Close(); _ = control.Close() }()
	e = server.ListenAndServe()
	if s.health != nil && s.health.reasonCode() != "" {
		return s.health.quarantineError()
	}
	if errors.Is(e, http.ErrServerClosed) {
		return nil
	}
	return e
}

// URL is used only for validated operator configuration, never arbitrary workload input.
func ForgejoRule(origin, repo string) (api.HTTPSRule, error) {
	u, e := url.Parse(origin)
	if e != nil || u.Scheme != "https" || u.Port() != "" && u.Port() != "443" {
		return api.HTTPSRule{}, errors.New("Forgejo requires HTTPS on port 443")
	}
	return api.HTTPSRule{Host: u.Hostname(), Methods: []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}, Paths: []string{"/" + repo + ".git", "/api/v1/repos/" + repo}}, nil
}

var repositoryName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)

// GitHubRules allows git transport on github.com and the REST API for one
// repository on api.github.com. Callers leave both hosts off the private-host
// list so a private DNS answer is rejected.
func GitHubRules(repo string) ([]api.HTTPSRule, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || strings.Contains(name, "/") || !repositoryName.MatchString(owner) || !repositoryName.MatchString(name) {
		return nil, errors.New("GitHub repository must be owner/name")
	}
	return []api.HTTPSRule{
		{Host: "github.com", Methods: []string{"GET", "POST"}, Paths: []string{"/" + repo + ".git"}},
		{Host: "api.github.com", Methods: []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}, Paths: []string{"/repos/" + repo}},
	}, nil
}
