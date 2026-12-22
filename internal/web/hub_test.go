package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/hubadmin"
)

type fakeHub struct {
	offer   hubadmin.Offer
	devices hubadmin.Devices
}

func (f *fakeHub) Pair(context.Context) (hubadmin.Offer, error) { return f.offer, nil }
func (f *fakeHub) Devices(context.Context) (hubadmin.Devices, error) {
	return f.devices, nil
}
func (f *fakeHub) Revoke(context.Context, string) (bool, error) { return true, nil }

func TestHubPairingRequiresOIDCAndSetsNoStore(t *testing.T) {
	now := time.Now()
	backend := &fakeHub{offer: hubadmin.Offer{
		Available:  true,
		Endpoint:   "wss://hub.example.com",
		PairingURL: "orca://pair?code=abc",
		DeviceID:   "phone-1",
		ExpiresAt:  now.Add(2 * time.Minute).UnixMilli(),
		QRDataURL:  "data:image/png;base64,abc",
	}}
	s := &Server{Hub: &Hub{Backend: backend, Endpoint: "wss://hub.example.com"}, OIDC: &OIDC{}}

	req := httptest.NewRequest("POST", "/api/v1/hub/pairing", nil)
	rec := httptest.NewRecorder()
	s.mintHubPairing(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("got %d", rec.Code)
	}

	req = httptest.NewRequest("POST", "/api/v1/hub/pairing", nil)
	req = req.WithContext(context.WithValue(context.WithValue(req.Context(), actorKey{}, "https://auth.example.com#steve"), authKey{}, "oidc"))
	rec = httptest.NewRecorder()
	s.mintHubPairing(rec, req)
	if rec.Code != 200 {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(rec.Header().Get("Cache-Control"))
	}
	var offer hubadmin.Offer
	if json.Unmarshal(rec.Body.Bytes(), &offer) != nil || offer.PairingURL == "" {
		t.Fatal(rec.Body.String())
	}
}

func TestHubDisabledIsNotFound(t *testing.T) {
	s := &Server{OIDC: &OIDC{}}
	req := httptest.NewRequest("GET", "/api/v1/hub/devices", nil)
	req = req.WithContext(context.WithValue(context.WithValue(req.Context(), actorKey{}, "https://auth.example.com#steve"), authKey{}, "oidc"))
	rec := httptest.NewRecorder()
	s.listHubDevices(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestHubEndpointsRequireOIDCMethod(t *testing.T) {
	s := &Server{Hub: &Hub{Backend: &fakeHub{}, Endpoint: "wss://hub.example.com"}, OIDC: &OIDC{}}
	endpoints := []struct {
		name    string
		method  string
		path    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{"pairing", "POST", "/api/v1/hub/pairing", s.mintHubPairing},
		{"devices", "GET", "/api/v1/hub/devices", s.listHubDevices},
		{"revoke", "DELETE", "/api/v1/hub/devices/phone-1", s.revokeHubDevice},
	}
	cases := []struct {
		name   string
		actor  string
		auth   string
		status int
	}{
		{"oidc", "https://auth.example.com#steve", "oidc", http.StatusOK},
		{"bearer", "automation-token", "bearer", http.StatusForbidden},
		{"static", "static-operator", "basic", http.StatusForbidden},
		{"static login", "static-operator", "static", http.StatusForbidden},
		{"no actor", "", "", http.StatusForbidden},
		{"oidc method without actor", "", "oidc", http.StatusForbidden},
	}
	for _, e := range endpoints {
		for _, tc := range cases {
			t.Run(e.name+"/"+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(e.method, e.path, nil)
				ctx := req.Context()
				if tc.actor != "" {
					ctx = context.WithValue(ctx, actorKey{}, tc.actor)
				}
				if tc.auth != "" {
					ctx = context.WithValue(ctx, authKey{}, tc.auth)
				}
				req = req.WithContext(ctx)
				req.SetPathValue("id", "phone-1")
				rec := httptest.NewRecorder()
				e.handler(rec, req)
				if rec.Code != tc.status {
					t.Fatalf("got %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
				}
			})
		}
	}
}

func TestConsoleCSPAllowsDataImagesOnly(t *testing.T) {
	var img string
	for _, d := range strings.Split(consoleCSP, ";") {
		if f := strings.Fields(d); len(f) > 0 && f[0] == "img-src" {
			img = strings.Join(f[1:], " ")
		}
	}
	if img != "'self' data:" {
		t.Fatalf("img-src %q", img)
	}
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(consoleCSP, want) {
			t.Fatalf("CSP lost %q: %s", want, consoleCSP)
		}
	}
}
