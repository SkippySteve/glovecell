package apiproviders

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// The documents a project carries for its API-key providers.
//
// The worker's copy (model-access Secret, key DocumentKey, mounted at
// /run/model/api-providers) has what a client needs to call the endpoint:
// base URL, models and the cell's stand-in token. The proxy's copy (proxy-ca
// Secret, same key, mounted at /tls/api-providers) has what the proxy needs to
// admit and rewrite a request: host, path prefix and the stand-in it accepts.
// The real key is a separate proxy-ca key per endpoint (GatewayKeyFile).

const (
	// DocumentKey is the Secret key of both documents.
	DocumentKey = "api-providers"
	// MaxPerProject bounds how many API providers one project may use.
	MaxPerProject = 8
	// CellTokenPrefix starts every stand-in token, so it is recognisable in
	// logs and never mistaken for a provider's own key format.
	CellTokenPrefix = "apc-api-"
	maxDocument     = 64 << 10
)

// GatewayKeyFile is the proxy-ca key holding endpoint id's real API key.
func GatewayKeyFile(id string) string { return "api-key-" + id }

// GatewayKey is the content of a GatewayKeyFile: the key together with the
// route it belongs to. The proxy reads the route document and the key file
// separately; it injects the key only when both name the same host and path,
// so a Secret update between the two reads can never pair one host's request
// with another host's key.
type GatewayKey struct {
	Host       string `json:"host"`
	PathPrefix string `json:"pathPrefix"`
	Key        string `json:"key"`
}

// MarshalGatewayKey encodes key bound to route.
func MarshalGatewayKey(route GatewayEntry, key []byte) []byte {
	raw, _ := json.Marshal(GatewayKey{Host: route.Host, PathPrefix: route.PathPrefix, Key: string(key)})
	return raw
}

// ParseGatewayKey reads a GatewayKeyFile and returns the key only when it is
// bound to route.
func ParseGatewayKey(raw []byte, route GatewayEntry) ([]byte, error) {
	var k GatewayKey
	if err := strictDecode(raw, &k); err != nil {
		return nil, errors.New("invalid API provider key file")
	}
	if k.Host != route.Host || k.PathPrefix != route.PathPrefix {
		return nil, errors.New("API provider key belongs to another route")
	}
	if ValidKey([]byte(k.Key)) != nil {
		return nil, errors.New("invalid API provider key")
	}
	return []byte(k.Key), nil
}

// WorkerEntry is one endpoint in the worker's document.
type WorkerEntry struct {
	BaseURL     string   `json:"baseURL"`
	Models      []string `json:"models"`
	DisplayName string   `json:"displayName,omitempty"`
	// Token is the cell's stand-in. It works only through this cell's proxy.
	Token string `json:"token"`
}

// GatewayEntry is one endpoint in the proxy's document.
type GatewayEntry struct {
	Host       string `json:"host"`
	PathPrefix string `json:"pathPrefix"`
	CellToken  string `json:"cellToken"`
}

func strictDecode(raw []byte, v any) error {
	if len(raw) > maxDocument {
		return errors.New("API provider document too large")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return errors.New("invalid API provider document")
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("invalid API provider document")
	}
	return nil
}

func validCellToken(t string) bool {
	return strings.HasPrefix(t, CellTokenPrefix) && len(t) > len(CellTokenPrefix)+16 && len(t) <= 128 && ValidKey([]byte(t)) == nil
}

// ParseWorker reads and checks the worker's document.
func ParseWorker(raw []byte) (map[string]WorkerEntry, error) {
	var doc map[string]WorkerEntry
	if err := strictDecode(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc) > MaxPerProject {
		return nil, errors.New("too many API providers")
	}
	for id, e := range doc {
		if ValidID(id) != nil {
			return nil, errors.New("invalid API provider id")
		}
		norm, err := (Endpoint{BaseURL: e.BaseURL, Models: e.Models, DisplayName: e.DisplayName}).Normalize()
		if err != nil || norm.BaseURL != e.BaseURL {
			return nil, errors.New("invalid API provider endpoint")
		}
		if !validCellToken(e.Token) {
			return nil, errors.New("API provider documents carry only cell tokens")
		}
	}
	return doc, nil
}

// ParseGateway reads and checks the proxy's document. Two endpoints may not
// share a host: the proxy would not know which key to send.
func ParseGateway(raw []byte) (map[string]GatewayEntry, error) {
	var doc map[string]GatewayEntry
	if err := strictDecode(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc) > MaxPerProject {
		return nil, errors.New("too many API providers")
	}
	hosts := map[string]bool{}
	for id, e := range doc {
		if ValidID(id) != nil || publicHostname(e.Host) != nil || e.Host != strings.ToLower(e.Host) {
			return nil, errors.New("invalid API provider entry")
		}
		if !strings.HasPrefix(e.PathPrefix, "/") || !strings.HasSuffix(e.PathPrefix, "/") || strings.Contains(e.PathPrefix, "%") || strings.Contains(e.PathPrefix, "//") || strings.Contains(e.PathPrefix, "/../") || strings.Contains(e.PathPrefix, "/./") {
			return nil, errors.New("invalid API provider path")
		}
		if !validCellToken(e.CellToken) {
			return nil, errors.New("invalid API provider cell token")
		}
		if hosts[e.Host] {
			return nil, errors.New("two API providers share a host")
		}
		hosts[e.Host] = true
	}
	return doc, nil
}
