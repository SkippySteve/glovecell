package proxy

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"

	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/apiproviders"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/credentials"
)

// API-key providers (internal/apiproviders). The controller gives this proxy,
// and only this proxy, the project's opted-in endpoints (host, path prefix
// and the cell's stand-in token) and each endpoint's real key. The worker
// holds only the stand-in.
//
// A request to an endpoint's host is admitted only with GET or POST, under
// the endpoint's path, and with the cell's stand-in as its bearer token. The
// proxy then replaces the stand-in with the real key. Every request rereads
// both files, so a withdrawn endpoint or a rotated key applies to the next
// request. An endpoint host always takes this path, even when a fixed rule
// also names it, so its key can never be sent or skipped any other way.

// apiRoute returns the endpoint id and route for host when this project uses
// an API provider there. An unreadable or invalid document admits nothing.
func (s *Server) apiRoute(host string) (string, apiproviders.GatewayEntry, bool) {
	if s.APIProviders == nil {
		return "", apiproviders.GatewayEntry{}, false
	}
	raw, err := s.APIProviders()
	if err != nil || len(raw) == 0 {
		return "", apiproviders.GatewayEntry{}, false
	}
	doc, err := apiproviders.ParseGateway(raw)
	if err != nil {
		return "", apiproviders.GatewayEntry{}, false
	}
	for id, e := range doc {
		if e.Host == host {
			return id, e, true
		}
	}
	return "", apiproviders.GatewayEntry{}, false
}

func (s *Server) apiProviderHost(host string) bool {
	_, _, ok := s.apiRoute(host)
	return ok
}

// apiPathAllowed admits GET and POST strictly under the endpoint's path.
func apiPathAllowed(e apiproviders.GatewayEntry, method, path string) bool {
	if method != http.MethodGet && method != http.MethodPost {
		return false
	}
	if !strings.HasPrefix(path, e.PathPrefix) || strings.Contains(path, "%") {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// apiProviderAllowed admits a request on an API provider route. The bearer
// check and key swap follow in apiProviderCredentials.
func (s *Server) apiProviderAllowed(host, method, path string) bool {
	_, e, ok := s.apiRoute(host)
	return ok && apiPathAllowed(e, method, path)
}

// apiProviderCredentials swaps the cell's stand-in for the endpoint's real
// key. Requests to other hosts pass unchanged.
func (s *Server) apiProviderCredentials(r *http.Request) error {
	id, e, ok := s.apiRoute(r.URL.Hostname())
	if !ok {
		return nil
	}
	if !apiPathAllowed(e, r.Method, r.URL.Path) || r.URL.RawQuery != "" && r.Method != http.MethodGet {
		return credentials.ErrPermissionDenied
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+e.CellToken)) != 1 {
		return credentials.ErrPermissionDenied
	}
	if s.APIKey == nil {
		return credentials.ErrUnavailable
	}
	key, err := s.APIKey(id)
	if err != nil || apiproviders.ValidKey(key) != nil {
		return credentials.ErrUnavailable
	}
	// Only the bearer token authenticates: drop anything else a client might
	// send in its place or alongside it.
	r.Header.Del("Cookie")
	r.Header.Del("X-Api-Key")
	r.Header.Del("Api-Key")
	r.Header.Set("Authorization", "Bearer "+string(key))
	return nil
}

func gatewayAPIKey(id string) ([]byte, error) {
	if apiproviders.ValidID(id) != nil {
		return nil, errors.New("invalid API provider id")
	}
	raw, err := os.ReadFile("/tls/" + apiproviders.GatewayKeyFile(id))
	if err != nil {
		return nil, err
	}
	return []byte(strings.TrimSpace(string(raw))), nil
}
