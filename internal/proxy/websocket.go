package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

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
//   - HTTP/1.1 only, one upgrade per tunnel, at most maxWebSockets open at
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
		!httpguts.HeaderValuesContainsToken(req.Header["Connection"], "upgrade") || req.Header.Get("Sec-WebSocket-Version") != "13" || len(keys) != 1 ||
		req.ContentLength != 0 || len(req.TransferEncoding) != 0 {
		return false
	}
	key, err := base64.StdEncoding.DecodeString(keys[0])
	return err == nil && len(key) == 16
}

// WebSocketAllowed reports whether a project rule with WEBSOCKET covers host
// and path. Platform allows and reference rules never do.
func WebSocketAllowed(c Config, host, path string) bool {
	if !pathSafe(path) || PlatformDenied(c.Platform, host) {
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
	return !webSocketHandshake(req) || targetMalformed(host, req) || s.credentialHost(host) || !WebSocketAllowed(s.Config, host, req.URL.Path)
}

// serveWebSocket handles one upgrade request on an HTTP/1.1 tunnel and, if the
// upstream switches protocols, relays bytes both ways until either side
// closes, the lifetime ends or the tunnel is cancelled.
func (s *Server) serveWebSocket(ctx context.Context, conn net.Conn, raw net.Conn, client *bufio.Reader, host string, req *http.Request) {
	req.Body.Close()
	if s.webSocketRefused(host, req) {
		traceRequestStatus(host, req, 403)
		countRequest(ctx, "websocket_denied", 403)
		writeError(conn, 403, "request denied")
		return
	}
	select {
	case s.webSockets <- struct{}{}:
		defer func() { <-s.webSockets }()
	default:
		countRequest(ctx, "websocket_busy", 503)
		writeError(conn, 503, "too many WebSockets")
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
	res, err := s.roundTrip(req.WithContext(ctx))
	if err != nil {
		slog.Warn("proxy upstream request failed", "failure_kind", failureKind(err))
		countRequest(ctx, "upstream_error", 502)
		writeError(conn, 502, "upstream unavailable")
		return
	}
	defer res.Body.Close()
	traceRequestStatus(host, req, res.StatusCode)
	if res.StatusCode != http.StatusSwitchingProtocols {
		// The upstream declined the upgrade: relay its answer as an ordinary response.
		countRequest(ctx, "forwarded", res.StatusCode)
		dropHopHeaders(res.Header)
		res.Close = true
		_ = res.Write(conn)
		return
	}
	upstream, ok := res.Body.(io.ReadWriteCloser)
	if !ok || !strings.EqualFold(res.Header.Get("Upgrade"), "websocket") {
		countRequest(ctx, "upstream_error", 502)
		writeError(conn, 502, "upstream switched to another protocol")
		return
	}
	header := res.Header.Clone()
	dropHopHeaders(header)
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
