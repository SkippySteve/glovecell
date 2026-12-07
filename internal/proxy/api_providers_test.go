package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/credentials"
)

const (
	apiStandIn = "apc-api-ssssssssssssssssssssssss"
	apiRealKey = "sk-real-0123456789"
)

func apiServer(doc string, key func(string) ([]byte, error)) *Server {
	return &Server{
		APIProviders: func() ([]byte, error) { return []byte(doc), nil },
		APIKey:       key,
	}
}

var apiDoc = `{"models":{"host":"api.models.example","pathPrefix":"/v1/","cellToken":"` + apiStandIn + `"}}`

func realKey(id string) ([]byte, error) {
	if id != "models" {
		return nil, errors.New("no key")
	}
	return []byte(apiRealKey), nil
}

func apiRequest(method, target, auth string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}

func TestAPIProviderSwapsStandInForKey(t *testing.T) {
	s := apiServer(apiDoc, realKey)
	r := apiRequest("POST", "https://api.models.example/v1/chat/completions", "Bearer "+apiStandIn)
	r.Header.Set("Cookie", "session=1")
	r.Header.Set("X-Api-Key", "smuggled")
	if err := s.apiProviderCredentials(r); err != nil {
		t.Fatal(err)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer "+apiRealKey {
		t.Fatalf("Authorization = %q", got)
	}
	if r.Header.Get("Cookie") != "" || r.Header.Get("X-Api-Key") != "" {
		t.Fatal("other credentials were forwarded")
	}
	if !s.apiProviderHost("api.models.example") || !s.apiProviderAllowed("api.models.example", "GET", "/v1/models") {
		t.Fatal("opted-in endpoint not admitted")
	}
}

func TestAPIProviderRefusals(t *testing.T) {
	s := apiServer(apiDoc, realKey)
	for name, r := range map[string]*http.Request{
		"no token":          apiRequest("POST", "https://api.models.example/v1/chat/completions", ""),
		"real key sent":     apiRequest("POST", "https://api.models.example/v1/chat/completions", "Bearer "+apiRealKey),
		"other token":       apiRequest("POST", "https://api.models.example/v1/chat/completions", "Bearer apc-api-someone-elses-token"),
		"outside path":      apiRequest("POST", "https://api.models.example/admin/keys", "Bearer "+apiStandIn),
		"path prefix only":  apiRequest("GET", "https://api.models.example/v1", "Bearer "+apiStandIn),
		"sibling prefix":    apiRequest("POST", "https://api.models.example/v10/chat", "Bearer "+apiStandIn),
		"dot segments":      apiRequest("POST", "https://api.models.example/v1/../admin", "Bearer "+apiStandIn),
		"method":            apiRequest("DELETE", "https://api.models.example/v1/files/1", "Bearer "+apiStandIn),
		"post with a query": apiRequest("POST", "https://api.models.example/v1/chat/completions?x=1", "Bearer "+apiStandIn),
	} {
		before := r.Header.Get("Authorization")
		if err := s.apiProviderCredentials(r); !errors.Is(err, credentials.ErrPermissionDenied) {
			t.Errorf("%s: err = %v", name, err)
		}
		if r.Header.Get("Authorization") != before {
			t.Errorf("%s: the key was attached to a refused request", name)
		}
	}
	if s.apiProviderAllowed("api.models.example", "PUT", "/v1/x") || s.apiProviderAllowed("api.models.example", "POST", "/v2/x") {
		t.Fatal("a refused route was admitted")
	}
}

func TestAPIProviderOtherHostsUntouched(t *testing.T) {
	s := apiServer(apiDoc, realKey)
	r := apiRequest("POST", "https://other.example/v1/chat/completions", "Bearer "+apiStandIn)
	if err := s.apiProviderCredentials(r); err != nil {
		t.Fatal(err)
	}
	if r.Header.Get("Authorization") != "Bearer "+apiStandIn {
		t.Fatal("a request to another host was rewritten")
	}
	if s.apiProviderHost("other.example") {
		t.Fatal("a host without an endpoint was admitted")
	}
}

func TestAPIProviderFailsClosed(t *testing.T) {
	ok := "Bearer " + apiStandIn
	target := "https://api.models.example/v1/chat/completions"
	// A missing key refuses the request instead of sending the stand-in on.
	s := apiServer(apiDoc, func(string) ([]byte, error) { return nil, errors.New("gone") })
	if err := s.apiProviderCredentials(apiRequest("POST", target, ok)); !errors.Is(err, credentials.ErrUnavailable) {
		t.Fatal("missing key:", err)
	}
	s = apiServer(apiDoc, func(string) ([]byte, error) { return []byte("has space in it"), nil })
	if err := s.apiProviderCredentials(apiRequest("POST", target, ok)); !errors.Is(err, credentials.ErrUnavailable) {
		t.Fatal("unusable key:", err)
	}
	// An invalid or withdrawn document admits nothing.
	for _, doc := range []string{"", "{", `{"models":{"host":"api.models.example","pathPrefix":"/v1/","cellToken":"` + apiStandIn + `","extra":1}}`, `{"models":{"host":"10.0.0.1","pathPrefix":"/","cellToken":"` + apiStandIn + `"}}`} {
		s = apiServer(doc, realKey)
		if s.apiProviderHost("api.models.example") || s.apiProviderAllowed("api.models.example", "POST", "/v1/chat") {
			t.Fatalf("document %q admitted a route", doc)
		}
	}
	if (&Server{}).apiProviderHost("api.models.example") {
		t.Fatal("a proxy without API providers admitted a host")
	}
}

// TestAPIProviderThroughTheProxy sends real requests through the proxy, over
// HTTP/1.1 and HTTP/2, and checks what reaches the upstream.
func TestAPIProviderThroughTheProxy(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Host+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Write([]byte("model"))
	}))
	t.Cleanup(upstream.Close)
	cert, key, err := GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{Rules: []api.HTTPSRule{{Host: "git.example.com", Methods: []string{"GET"}, Paths: []string{"/repo.git"}}}}, cert, key)
	if err != nil {
		t.Fatal(err)
	}
	var docMu sync.Mutex
	doc := apiDoc
	p.APIProviders = func() ([]byte, error) { docMu.Lock(); defer docMu.Unlock(); return []byte(doc), nil }
	p.APIKey = realKey
	upstreamURL, _ := url.Parse(upstream.URL)
	roots := x509.NewCertPool()
	roots.AddCert(upstream.Certificate())
	p.Transport.TLSClientConfig = &tls.Config{RootCAs: roots, ServerName: "example.com"}
	p.Transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstreamURL.Host)
	}
	server := httptest.NewServer(p)
	t.Cleanup(server.Close)
	serverURL, _ := url.Parse(server.URL)
	ca := x509.NewCertPool()
	ca.AppendCertsFromPEM(cert)
	clients := map[string]*http.Client{
		"http1": {Transport: &http.Transport{Proxy: http.ProxyURL(serverURL), TLSClientConfig: &tls.Config{RootCAs: ca}, DisableKeepAlives: true}},
		"http2": {Transport: &http.Transport{Proxy: http.ProxyURL(serverURL), TLSClientConfig: &tls.Config{RootCAs: ca}, ForceAttemptHTTP2: true}},
	}
	call := func(c *http.Client, method, target, token string) int {
		req, _ := http.NewRequest(method, target, strings.NewReader("{}"))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := c.Do(req)
		if err != nil {
			return 0
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode
	}
	chat := "https://api.models.example/v1/chat/completions"
	for name, c := range clients {
		mu.Lock()
		seen = nil
		mu.Unlock()
		if got := call(c, "POST", chat, apiStandIn); got != 200 {
			t.Fatalf("%s: opted-in request = %d", name, got)
		}
		for _, bad := range []struct{ method, target, token string }{
			{"POST", chat, ""},
			{"POST", chat, apiRealKey},
			{"POST", "https://api.models.example/admin", apiStandIn},
			{"DELETE", "https://api.models.example/v1/files/1", apiStandIn},
			{"POST", "https://not-opted-in.example/v1/chat/completions", apiStandIn},
		} {
			if got := call(c, bad.method, bad.target, bad.token); got == 200 {
				t.Fatalf("%s: reached the upstream: %v", name, bad)
			}
		}
		mu.Lock()
		got := slices.Clone(seen)
		mu.Unlock()
		if len(got) != 1 || got[0] != "api.models.example /v1/chat/completions Bearer "+apiRealKey {
			t.Fatalf("%s: upstream saw %q", name, got)
		}
	}
	// Withdrawing the endpoint applies to the next request.
	docMu.Lock()
	doc = "{}"
	docMu.Unlock()
	if got := call(clients["http1"], "POST", chat, apiStandIn); got == 200 {
		t.Fatal("withdrawn endpoint still reachable")
	}
}
