package proxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
)

// Plain HTTP is the one way a request leaves the cell unencrypted: an agent
// sends an absolute-form request ("GET http://host/path") to the proxy, and
// a project rule with PlainHTTP allows its exact host, method and path. Some
// package mirrors and installers only offer http://.
//
// Anyone on the network path can read and change that traffic, so:
//   - only an exact host on a project's own rule can allow it: no wildcard,
//     no reference rule, no platform allow, no vendor telemetry endpoint;
//   - the proxy never adds a credential, and refuses hosts where it would
//     (Git, GitHub, providers, the reader) and requests carrying a cell's
//     provider stand-in token;
//   - it dials port 80 at public addresses only, without the private-host
//     exception that HTTPS rules have;
//   - there are no WebSockets and no CONNECT to port 80.

// validatePlainRule checks a project rule's PlainHTTP opt-in at save time.
func validatePlainRule(c Config, r api.HTTPSRule) error {
	if !r.PlainHTTP {
		return nil
	}
	if strings.HasPrefix(r.Host, "*.") {
		return errors.New("plain HTTP needs an exact host")
	}
	if slices.Contains(r.Methods, WebSocketMethod) {
		return errors.New("plain HTTP rules cannot allow WEBSOCKET")
	}
	if slices.Contains(VendorTelemetryHosts(), r.Host) || slices.Contains(c.PrivateHosts, r.Host) {
		return errors.New("plain HTTP is not available on " + r.Host)
	}
	return nil
}

// PlainAllowed reports whether a project rule with PlainHTTP covers an
// http:// request. Platform allows never do.
func PlainAllowed(c Config, host, method, path string) bool {
	if method == WebSocketMethod || !pathSafe(path) || PlatformDenied(c.Platform, host) || vendorTelemetryEndpoint(host, path) {
		return false
	}
	for _, r := range c.Rules {
		if !r.PlainHTTP || r.Source != "" || r.Host != host || !slices.Contains(r.Methods, method) {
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

// PlainHosts lists the exact hosts of PlainHTTP rules, for the cell's network
// policy (port 80 egress from the proxy to these names only).
func PlainHosts(rules []api.HTTPSRule) []string {
	var hosts []string
	for _, r := range rules {
		if r.PlainHTTP && r.Source == "" && !strings.HasPrefix(r.Host, "*.") && !slices.Contains(hosts, r.Host) {
			hosts = append(hosts, r.Host)
		}
	}
	return hosts
}

// plainRefused is the check before any policy: an absolute http:// target on
// port 80, a lowercase host, no user info, no escapes and no upgrade. For an
// absolute target net/http sets r.Host from the URL and ignores the Host
// header, so the r.Host comparison only guards against that changing.
func plainRefused(r *http.Request) bool {
	u := r.URL
	if u.Scheme != "http" || u.User != nil || u.Hostname() == "" || u.Hostname() != strings.ToLower(u.Hostname()) {
		return true
	}
	if p := u.Port(); p != "" && p != "80" {
		return true
	}
	if strings.TrimSuffix(r.Host, ":80") != u.Hostname() || strings.Contains(u.EscapedPath(), "%") || u.Fragment != "" {
		return true
	}
	return r.Header.Get("Upgrade") != "" || r.Method == "CONNECT"
}

// plainRefusal names why PlainAllowed refused a request, reading only the
// project's PlainHTTP rules (the host has one, or servePlain is not reached).
func (s *Server) plainRefusal(host string, r *http.Request) string {
	path := r.URL.Path
	switch {
	case PlatformDenied(s.Config.Platform, host):
		return reasonPlatformDenied
	case !pathSafe(path):
		return reasonUnsafePath
	case vendorTelemetryEndpoint(host, path):
		return reasonTelemetryOff
	}
	hostRule := false
	for _, rule := range s.Config.Rules {
		if !rule.PlainHTTP || rule.Source != "" || rule.Host != host {
			continue
		}
		hostRule = true
		if slices.Contains(rule.Methods, r.Method) {
			return reasonPath
		}
	}
	if hostRule {
		return reasonMethod
	}
	return reasonNoRule
}

// dialPlain dials port 80 at public addresses only.
func (s *Server) dialPlain(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, e := net.SplitHostPort(address)
	if e != nil || port != "80" {
		return nil, errors.New("plain HTTP dials port 80 only")
	}
	if PlatformDenied(s.Config.Platform, host) {
		return nil, errors.New("host denied by platform floor")
	}
	ips, e := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if e != nil || len(ips) == 0 {
		return nil, errors.New("upstream resolution failed")
	}
	for _, ip := range ips {
		if !PublicIP(ip) {
			return nil, errors.New("upstream resolves to a prohibited address")
		}
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	return d.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
}

func newPlainTransport(dial func(context.Context, string, string) (net.Conn, error)) *http.Transport {
	return &http.Transport{Proxy: nil, DialContext: dial, ResponseHeaderTimeout: 30 * time.Second, DisableKeepAlives: true, ForceAttemptHTTP2: false}
}

// servePlain handles one absolute-form http:// request.
func (s *Server) servePlain(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if plainRefused(r) {
		countRequest(ctx, "bad_request", 403)
		httpRefusal(w, http.StatusForbidden, "request denied", reasonMalformed)
		return
	}
	host := r.URL.Hostname()
	traceRequestRoute(host, r)
	if s.credentialHost(host) || carriesCellToken(r) {
		traceRequestStatus(host, r, 403)
		countRequest(ctx, "request_denied", 403)
		httpRefusal(w, http.StatusForbidden, "request denied", reasonPlainCredentials)
		return
	}
	if !PlainAllowed(s.Config, host, r.Method, r.URL.Path) {
		traceRequestStatus(host, r, 403)
		countRequest(ctx, "request_denied", 403)
		httpRefusal(w, http.StatusForbidden, "request denied", s.plainRefusal(host, r))
		return
	}
	if overrideRefused(r, func(method string) bool { return PlainAllowed(s.Config, host, method, r.URL.Path) }) {
		traceRequestStatus(host, r, 403)
		countRequest(ctx, "request_denied", 403)
		httpRefusal(w, http.StatusForbidden, "request denied", reasonOverride)
		return
	}
	if r.ContentLength > 128<<20 {
		countRequest(ctx, "too_large", 413)
		httpRefusal(w, http.StatusRequestEntityTooLarge, "request too large", reasonTooLarge)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		countRequest(ctx, "busy", 503)
		httpRefusal(w, http.StatusServiceUnavailable, "proxy busy", reasonBusy)
		return
	}
	forward := r.Clone(ctx)
	forward.RequestURI = ""
	forward.URL.Host = host
	forward.Host = host
	forward.Body = http.MaxBytesReader(w, r.Body, 128<<20)
	dropHopHeaders(forward.Header)
	forward.Header.Del("Proxy-Connection")
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, e := s.PlainTransport.RoundTrip(forward.WithContext(callCtx))
	if e != nil {
		slog.Warn("proxy plain HTTP request failed", "failure_kind", failureKind(e))
		countRequest(ctx, "upstream_error", 502)
		httpRefusal(w, http.StatusBadGateway, "upstream unavailable", reasonUpstream)
		return
	}
	defer res.Body.Close()
	traceRequestStatus(host, r, res.StatusCode)
	countRequest(ctx, "plain_forwarded", res.StatusCode)
	dropHopHeaders(res.Header)
	for key, values := range res.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(flushingWriter{w}, io.LimitReader(res.Body, 128<<20))
}
