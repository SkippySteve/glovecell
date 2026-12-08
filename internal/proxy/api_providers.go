package proxy

import (
	"bytes"
	"crypto/subtle"
	"errors"
	"io"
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
	// Refuse every form an upstream might read as another path: escapes,
	// doubled slashes, matrix parameters, backslashes and control characters.
	if !strings.HasPrefix(path, e.PathPrefix) || strings.ContainsAny(path, "%;\\") || strings.Contains(path, "//") || strings.IndexFunc(path, func(r rune) bool { return r < 0x21 || r == 0x7f }) >= 0 {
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
// key and returns that key, so the response can be scrubbed of it. Requests to
// other hosts pass unchanged (nil key).
func (s *Server) apiProviderCredentials(r *http.Request) ([]byte, error) {
	id, e, ok := s.apiRoute(r.URL.Hostname())
	if !ok {
		// A stand-in never leaves the proxy: when its route is gone (revoked
		// between admission and here), the request fails instead.
		if strings.Contains(r.Header.Get("Authorization"), apiproviders.CellTokenPrefix) {
			return nil, credentials.ErrUnavailable
		}
		return nil, nil
	}
	if !apiPathAllowed(e, r.Method, r.URL.Path) || r.URL.RawQuery != "" && r.Method != http.MethodGet {
		return nil, credentials.ErrPermissionDenied
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+e.CellToken)) != 1 {
		return nil, credentials.ErrPermissionDenied
	}
	if s.APIKey == nil {
		return nil, credentials.ErrUnavailable
	}
	raw, err := s.APIKey(id)
	if err != nil {
		return nil, credentials.ErrUnavailable
	}
	key, err := apiproviders.ParseGatewayKey(raw, e)
	if err != nil {
		return nil, credentials.ErrUnavailable
	}
	// Only the bearer token authenticates: drop anything else a client might
	// send in its place or alongside it.
	r.Header.Del("Cookie")
	r.Header.Del("X-Api-Key")
	r.Header.Del("Api-Key")
	r.Header.Set("Authorization", "Bearer "+string(key))
	// Ask for a body the scrubber can read: without Accept-Encoding the
	// transport requests gzip itself and hands back the decoded body.
	r.Header.Del("Accept-Encoding")
	return key, nil
}

// apiKeyRedacted replaces the real key wherever an endpoint echoes it back.
const apiKeyRedacted = "[API key removed by the Glovecell proxy]"

// scrubAPIResponse removes the real key from a response before it reaches the
// cell: an endpoint that echoes request headers (a debug route, an error page)
// would otherwise hand it over. Headers are rewritten; the body is streamed
// through a replacer. A body the proxy cannot read (still encoded) is refused.
func scrubAPIResponse(res *http.Response, key []byte) error {
	if enc := res.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return errors.New("encoded API provider response")
	}
	redactHeader(res.Header, key)
	redactHeader(res.Trailer, key)
	res.Body = &keyScrubber{body: res.Body, key: key, res: res}
	res.ContentLength = -1
	res.Header.Del("Content-Length")
	return nil
}

func redactHeader(h http.Header, key []byte) {
	for _, values := range h {
		for i, v := range values {
			values[i] = strings.ReplaceAll(v, string(key), apiKeyRedacted)
		}
	}
}

// keyScrubber streams body with every occurrence of key replaced. It holds
// back only a tail that could be the start of key, so streamed responses are
// not delayed.
type keyScrubber struct {
	body    io.ReadCloser
	key     []byte
	res     *http.Response // trailers arrive with the end of the body
	pending []byte
	out     []byte
	eof     bool
	buf     [32 << 10]byte
}

func (k *keyScrubber) Read(p []byte) (int, error) {
	for len(k.out) == 0 {
		if k.eof {
			return 0, io.EOF
		}
		n, err := k.body.Read(k.buf[:])
		if err != nil && err != io.EOF {
			return 0, err
		}
		k.eof = err == io.EOF
		if k.eof && k.res != nil {
			redactHeader(k.res.Trailer, k.key)
		}
		data := append(k.pending, k.buf[:n]...)
		k.pending = nil
		for {
			i := bytes.Index(data, k.key)
			if i < 0 {
				break
			}
			k.out = append(k.out, data[:i]...)
			k.out = append(k.out, apiKeyRedacted...)
			data = data[i+len(k.key):]
		}
		keep := 0
		if !k.eof {
			for n := min(len(data), len(k.key)-1); n > 0; n-- {
				if bytes.HasPrefix(k.key, data[len(data)-n:]) {
					keep = n
					break
				}
			}
		}
		k.out = append(k.out, data[:len(data)-keep]...)
		k.pending = append([]byte(nil), data[len(data)-keep:]...)
	}
	n := copy(p, k.out)
	k.out = k.out[n:]
	return n, nil
}

func (k *keyScrubber) Close() error { return k.body.Close() }

func gatewayAPIKey(id string) ([]byte, error) {
	if apiproviders.ValidID(id) != nil {
		return nil, errors.New("invalid API provider id")
	}
	raw, err := os.ReadFile("/tls/" + apiproviders.GatewayKeyFile(id))
	if err != nil {
		return nil, err
	}
	return raw, nil
}
