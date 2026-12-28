package proxy

import (
	"net/http"
	"slices"
	"strings"
)

// Some servers and frameworks run the method or path a header names instead
// of the request line's. Forwarded unchecked, a rule that allows POST would
// let the agent send a DELETE, and a path rule would match one path while
// the server serves another.
var (
	methodOverrideHeaders = []string{"X-Http-Method-Override", "X-Http-Method", "X-Method-Override"}
	pathRewriteHeaders    = []string{"X-Original-Url", "X-Rewrite-Url"}
)

// overrideRefused reports whether req carries a path-rewrite header (never
// allowed), or a method override that is not one method token the policy
// also allows for this path. allowed answers for a method on req's path.
func overrideRefused(req *http.Request, allowed func(method string) bool) bool {
	for _, name := range pathRewriteHeaders {
		if _, ok := req.Header[name]; ok {
			return true
		}
	}
	for _, name := range methodOverrideHeaders {
		for _, v := range req.Header.Values(name) {
			method := strings.ToUpper(strings.TrimSpace(v))
			if !methodToken(method) || !allowed(method) {
				return true
			}
		}
	}
	return false
}

func methodToken(m string) bool {
	switch m {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		return true
	}
	return false
}

// hasOverride reports whether req carries any override or rewrite header.
// A WebSocket handshake is always a GET, so it refuses every one.
func hasOverride(req *http.Request) bool {
	for _, name := range slices.Concat(methodOverrideHeaders, pathRewriteHeaders) {
		if _, ok := req.Header[name]; ok {
			return true
		}
	}
	return false
}

// requestOverrideRefused applies overrideRefused to an inspected HTTPS
// request: the overriding method must pass the same rules as the request.
func (s *Server) requestOverrideRefused(host string, req *http.Request) bool {
	return overrideRefused(req, func(method string) bool {
		as := *req
		as.Method = method
		return !s.requestDenied(host, &as)
	})
}
