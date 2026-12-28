package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

// A refusal tells the agent why the proxy answered instead of the server, so
// it can ask for the right access or stop retrying. Every response the proxy
// writes itself carries a Proxy-Status header (RFC 9209) with an error type
// and the reason code in details, and a plain-text body: the short message,
// the reason in brackets, then one line of guidance. It never echoes the
// request or lists rules.
const proxyStatusName = "glovecell"

// Reason codes are a stable interface: agents and tools may match on them.
// docs/egress-protocols.md lists them.
const (
	reasonNoRule              = "no-rule-for-host"
	reasonMethod              = "method-not-allowed"
	reasonPath                = "path-not-allowed"
	reasonProviderRoute       = "provider-route-not-allowed"
	reasonUnsafePath          = "unsafe-path"
	reasonPlatformDenied      = "platform-denied"
	reasonTelemetryOff        = "vendor-telemetry-off"
	reasonPort                = "port-not-allowed"
	reasonMalformed           = "malformed-request"
	reasonHeaders             = "invalid-headers"
	reasonTooLarge            = "request-too-large"
	reasonConnect             = "connect-required"
	reasonWebSocket           = "websocket-not-allowed"
	reasonWebSocketLimit      = "websocket-limit"
	reasonUpgradeFailed       = "upstream-declined-upgrade"
	reasonGrant               = "download-grant-refused"
	reasonGrantHTTP2          = "download-grant-needs-http1"
	reasonDownloadSize        = "download-too-large"
	reasonGitRead             = "git-read-only"
	reasonProviderGrant       = "provider-grant-unavailable"
	reasonCredentials         = "credentials-unavailable"
	reasonBusy                = "proxy-busy"
	reasonRecovery            = "proxy-recovery"
	reasonInspection          = "inspection-unavailable"
	reasonUpstream            = "upstream-unavailable"
	reasonResponseUninspected = "response-not-inspected"
	reasonPlainCredentials    = "plain-http-no-credentials"
	reasonOverride            = "override-header-not-allowed"
)

type refusalKind struct {
	// proxyError is an RFC 9209 error type.
	proxyError string
	hint       string
}

const askOperator = "Ask the operator for it: name the host, method and path prefix, and say why the task needs it."

var refusalKinds = map[string]refusalKind{
	reasonNoRule:              {"http_request_denied", "No rule allows this host. " + askOperator},
	reasonMethod:              {"http_request_denied", "Rules name this host, but none allows this method. " + askOperator},
	reasonPath:                {"http_request_denied", "Rules allow this method on this host, but not this path. " + askOperator},
	reasonProviderRoute:       {"http_request_denied", "This host is reached through a provider connection, which allows only that provider's API routes."},
	reasonUnsafePath:          {"http_request_denied", "The path has a dot segment, a double slash, a backslash or a NUL byte. Send the normalised path; no rule can allow this one."},
	reasonPlatformDenied:      {"destination_ip_prohibited", "The platform refuses this host for every cell. A project rule cannot allow it."},
	reasonTelemetryOff:        {"http_request_denied", "Vendor telemetry is off for this project. The agent works without it; do not retry."},
	reasonPort:                {"http_request_denied", "Cells reach only the ports the platform opens (443 unless the operator added others). Use HTTPS on an open port."},
	reasonMalformed:           {"http_request_error", "The request named another host, used an absolute or percent-encoded target, or asked for a protocol switch. Send one plain request for the tunnel's host."},
	reasonHeaders:             {"http_request_error", "The request headers could not be read or exceed 32 KiB."},
	reasonTooLarge:            {"http_request_error", "Request bodies are limited to 128 MiB."},
	reasonConnect:             {"http_request_error", "The proxy accepts CONNECT to an HTTPS host, and plain http:// only for hosts a rule opts in. Use https://, or ask the operator to allow plain http:// for this exact host."},
	reasonWebSocket:           {"http_request_denied", "WebSockets need a WEBSOCKET rule for this host and path, and are never allowed on hosts where the proxy adds credentials. " + askOperator},
	reasonWebSocketLimit:      {"connection_limit_reached", "Too many WebSockets are open in this cell. Close one, then retry."},
	reasonUpgradeFailed:       {"http_upgrade_failed", "The server did not accept the WebSocket upgrade."},
	reasonGrant:               {"http_request_denied", "The download grant does not match this request, or it was used, revoked or expired. Ask the operator for a new download."},
	reasonGrantHTTP2:          {"http_request_denied", "Download grants are served over HTTP/1.1 only. Retry with HTTP/1.1."},
	reasonDownloadSize:        {"http_response_body_size", "The file is larger than the size the operator approved. Ask the operator for a new download with a larger limit."},
	reasonGitRead:             {"http_request_denied", "Private repositories are readable through git fetch and clone only."},
	reasonProviderGrant:       {"http_request_denied", "The provider connection for this cell expired, was revoked or is unavailable. Ask the operator to renew it."},
	reasonCredentials:         {"proxy_configuration_error", "The credential the proxy adds for this request is missing or not granted to this cell. Ask the operator to check the project's credentials."},
	reasonBusy:                {"connection_limit_reached", "The proxy has too many open tunnels. Retry shortly."},
	reasonRecovery:            {"proxy_internal_error", "The proxy is recovering and refuses all traffic until it is healthy. Retry later."},
	reasonInspection:          {"proxy_internal_error", "The proxy could not set up inspection for this host. Retry later."},
	reasonUpstream:            {"destination_unavailable", "The server could not be reached or did not answer in time."},
	reasonResponseUninspected: {"proxy_internal_error", "The provider's response could not be checked, so it was withheld."},
	reasonPlainCredentials:    {"http_request_denied", "Credentials never travel over plain http://, and hosts where the proxy adds them take https:// only. Use https://."},
	reasonOverride:            {"http_request_denied", "The request carries a header that makes some servers use another method (X-HTTP-Method-Override and similar) or another path (X-Original-URL, X-Rewrite-URL). Path headers are never allowed, and a method header only when the rules also allow that method here. Put the real method and path in the request line."},
}

// refusalHeader sets the Proxy-Status header and content type on h.
func refusalHeader(h http.Header, reason string) {
	kind := refusalKinds[reason]
	h.Set("Proxy-Status", fmt.Sprintf("%s; error=%s; details=%q", proxyStatusName, kind.proxyError, reason))
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
}

func refusalBody(message, reason string) string {
	return message + " (" + reason + ")\n" + refusalKinds[reason].hint + "\n"
}

// writeRefusal writes an HTTP/1.1 refusal on a tunnel and closes it.
func writeRefusal(w io.Writer, status int, message, reason string) {
	body := refusalBody(message, reason)
	res := http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), ProtoMajor: 1, ProtoMinor: 1, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Close: true}
	refusalHeader(res.Header, reason)
	_ = res.Write(w)
}

// httpRefusal writes a refusal through a ResponseWriter: the CONNECT
// response and HTTP/2 streams.
func httpRefusal(w http.ResponseWriter, status int, message, reason string) {
	refusalHeader(w.Header(), reason)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, refusalBody(message, reason))
}

// connectRefusal names why a CONNECT target is refused, in the order
// ServeHTTP checks.
func (s *Server) connectRefusal(host, port string, splitErr error) string {
	switch {
	case splitErr != nil || host != strings.ToLower(host):
		return reasonMalformed
	case !PlatformPortAllowed(s.Config.Platform, port):
		return reasonPort
	case PlatformDenied(s.Config.Platform, host):
		return reasonPlatformDenied
	}
	return reasonNoRule
}

// requestRefusal names why requestDenied refused a request, following the
// order of requestDenied and Allowed. It reads only the project's own rules.
func (s *Server) requestRefusal(host string, req *http.Request) string {
	path := req.URL.Path
	switch {
	case s.requestMalformed(host, req):
		return reasonMalformed
	case PlatformDenied(s.Config.Platform, host):
		return reasonPlatformDenied
	case !pathSafe(path):
		return reasonUnsafePath
	case vendorTelemetryEndpoint(host, path) && !s.Config.VendorTelemetry:
		return reasonTelemetryOff
	case vendorTelemetryEndpoint(host, path):
		return reasonMethod // telemetry endpoints take POST only
	}
	hostRule, methodRule := false, false
	for _, r := range s.Config.Rules {
		if !hostMatches(r.Host, host) {
			continue
		}
		hostRule = true
		for _, m := range r.Methods {
			if m == req.Method {
				methodRule = true
			}
		}
	}
	switch {
	case methodRule:
		return reasonPath
	case hostRule:
		return reasonMethod
	case s.brokeredProvider(host) != "" || s.apiProviderHost(host):
		return reasonProviderRoute
	}
	return reasonNoRule
}
