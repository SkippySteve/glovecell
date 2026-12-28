package proxy

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/apiproviders"
	"golang.org/x/net/http/httpguts"
)

// WebSocketMethod in a project rule's methods allows a WebSocket upgrade
// (RFC 6455) to that rule's hosts and paths. GET never implies it: an upgraded
// connection is a long-lived two-way stream whose messages the proxy cannot
// inspect, so each rule opts in.
//
// What the proxy still enforces on a WebSocket:
//   - the handshake must match a project rule (not a reference, platform or
//     brokered route) with WEBSOCKET, by host and path;
//   - no credential is ever added: hosts where the proxy injects one (GitHub,
//     brokered and API-key providers, Muse, the reader) refuse upgrades;
//   - HTTP/1.1 only (a client that offers only h2 in ALPN cannot upgrade),
//     one upgrade per tunnel, at most maxWebSockets open at
//     once, each closed after webSocketLifetime or when the proxy enters
//     recovery. Policy changes restart the proxy, which closes them all.
const WebSocketMethod = "WEBSOCKET"

const (
	maxWebSockets     = 8
	webSocketLifetime = time.Hour
)

// webSocketHandshake reports whether req is a well-formed RFC 6455 client
// handshake with no body.
func webSocketHandshake(req *http.Request) bool {
	upgrade := req.Header.Values("Upgrade")
	keys := req.Header.Values("Sec-WebSocket-Key")
	if req.Method != http.MethodGet || req.ProtoMajor != 1 || req.ProtoMinor != 1 || len(upgrade) != 1 || !strings.EqualFold(strings.TrimSpace(upgrade[0]), "websocket") ||
		!httpguts.HeaderValuesContainsToken(req.Header["Connection"], "upgrade") || len(req.Header.Values("Sec-WebSocket-Version")) != 1 || req.Header.Get("Sec-WebSocket-Version") != "13" || len(keys) != 1 ||
		req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		return false
	}
	key, err := base64.StdEncoding.DecodeString(keys[0])
	return err == nil && len(key) == 16
}

// webSocketAccept is the Sec-WebSocket-Accept value RFC 6455 requires for key.
func webSocketAccept(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// WebSocketAllowed reports whether a project rule with WEBSOCKET covers host
// and path. Platform allows and reference rules never do, and vendor
// telemetry endpoints stay POST-only.
func WebSocketAllowed(c Config, host, path string) bool {
	if !pathSafe(path) || PlatformDenied(c.Platform, host) || vendorTelemetryEndpoint(host, path) {
		return false
	}
	for _, r := range c.Rules {
		if r.Source != "" || !hostMatches(r.Host, host) || !slices.Contains(r.Methods, WebSocketMethod) {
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

// credentialHost reports hosts where the proxy may add a credential or route
// to a trusted service. A WebSocket there would carry it out of inspection.
func (s *Server) credentialHost(host string) bool {
	if s.Config.Reader != nil && host == s.Config.Reader.Host {
		return true
	}
	return providerForHost(host) != "" || s.apiProviderHost(host) || s.githubHostLive(host) || host == "github.com" || host == "api.github.com"
}

func (s *Server) webSocketRefused(host string, req *http.Request) bool {
	return !webSocketHandshake(req) || targetMalformed(host, req) || s.credentialHost(host) || !WebSocketAllowed(s.Config, host, req.URL.Path) || carriesCellToken(req) || hasOverride(req)
}

// carriesCellToken: an API-provider stand-in never leaves the proxy, even to
// a host the agent may otherwise reach.
func carriesCellToken(req *http.Request) bool {
	for _, v := range req.Header.Values("Authorization") {
		if strings.Contains(v, apiproviders.CellTokenPrefix) {
			return true
		}
	}
	return false
}

// serveWebSocket handles one upgrade request on an HTTP/1.1 tunnel and, if the
// upstream switches protocols, relays bytes both ways until either side
// closes, the lifetime ends or the tunnel is cancelled.
func (s *Server) serveWebSocket(ctx context.Context, conn net.Conn, raw net.Conn, client *bufio.Reader, host string, req *http.Request) {
	// The body is never read or drained: a handshake has none, and a refused
	// request ends the tunnel.
	if s.webSocketRefused(host, req) {
		traceRequestStatus(host, req, 403)
		countRequest(ctx, "websocket_denied", 403)
		writeRefusal(conn, 403, "request denied", reasonWebSocket)
		return
	}
	select {
	case s.webSockets <- struct{}{}:
		defer func() { <-s.webSockets }()
	default:
		countRequest(ctx, "websocket_busy", 503)
		writeRefusal(conn, 503, "too many WebSockets", reasonWebSocketLimit)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.webSocketLifetime)
	defer cancel()
	req.RequestURI = ""
	req.URL.Scheme = "https"
	req.URL.Host = host
	req.Host = host
	req.Body = http.NoBody
	dropHopHeaders(req.Header)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	res, err := s.roundTrip(req.WithContext(ctx), false)
	if err != nil {
		slog.Warn("proxy upstream request failed", "failure_kind", failureKind(err))
		countRequest(ctx, "upstream_error", 502)
		writeRefusal(conn, 502, "upstream unavailable", reasonUpstream)
		return
	}
	defer res.Body.Close()
	traceRequestStatus(host, req, res.StatusCode)
	if res.StatusCode != http.StatusSwitchingProtocols {
		// The upstream declined the upgrade. Its answer is a GET response, so
		// it reaches the worker only where a rule allows GET there, with the
		// ordinary two-minute cap rather than the WebSocket lifetime.
		if !Allowed(s.Config, host, http.MethodGet, req.URL.Path) {
			countRequest(ctx, "websocket_declined", 502)
			writeRefusal(conn, 502, "upstream declined the WebSocket upgrade", reasonUpgradeFailed)
			return
		}
		countRequest(ctx, "forwarded", res.StatusCode)
		capped := time.AfterFunc(2*time.Minute, func() { res.Body.Close(); conn.Close() })
		defer capped.Stop()
		dropResponseHopHeaders(res.Header)
		res.Close = true
		_ = res.Write(conn)
		return
	}
	upstream, ok := res.Body.(io.ReadWriteCloser)
	accept := res.Header.Values("Sec-WebSocket-Accept")
	if !ok || !strings.EqualFold(res.Header.Get("Upgrade"), "websocket") || len(accept) != 1 || accept[0] != webSocketAccept(req.Header.Get("Sec-WebSocket-Key")) {
		countRequest(ctx, "upstream_error", 502)
		writeRefusal(conn, 502, "upstream did not complete the WebSocket handshake", reasonUpgradeFailed)
		return
	}
	header := res.Header.Clone()
	dropResponseHopHeaders(header)
	header.Set("Connection", "Upgrade")
	header.Set("Upgrade", "websocket")
	out := bufio.NewWriter(conn)
	_, _ = out.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	_ = header.Write(out)
	_, _ = out.WriteString("\r\n")
	if out.Flush() != nil {
		return
	}
	countRequest(ctx, "websocket", 101)
	_ = raw.SetDeadline(time.Now().Add(s.webSocketLifetime))
	stop := context.AfterFunc(ctx, func() {
		upstream.Close()
		conn.Close()
	})
	defer stop()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, client); done <- struct{}{} }()
	go func() { _, _ = io.Copy(conn, upstream); done <- struct{}{} }()
	<-done
	upstream.Close()
	conn.Close()
	<-done
}
