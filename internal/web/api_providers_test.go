package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAPIProvidersManagedByOIDCOperator(t *testing.T) {
	e := providerFixture(t, false) // No lease source: API providers need none.
	body := `{"baseURL":"https://api.models.example/v1","models":["open-27b"],"apiKey":"sk-test-xxxxxxxxxxxx"}`
	bearer := func(r *http.Request) {
		r.Header.Del("Cookie")
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 32))
	}
	if code := e.do("PUT", "/api/v1/api-providers/models", body, bearer).Code; code != http.StatusForbidden {
		t.Fatal("automation credential added an API provider", code)
	}
	if code := e.do("PUT", "/api/v1/api-providers/Bad_ID", body).Code; code != http.StatusBadRequest {
		t.Fatal("invalid id accepted", code)
	}
	if code := e.do("PUT", "/api/v1/api-providers/models", `{"baseURL":"https://10.0.0.1/v1","models":["m"],"apiKey":"sk-test-xxxxxxxxxxxx"}`).Code; code != http.StatusBadRequest {
		t.Fatal("private address accepted", code)
	}
	res := e.do("PUT", "/api/v1/api-providers/models", body)
	if res.Code != 200 || strings.Contains(res.Body.String(), "sk-secret") {
		t.Fatal("create", res.Code, res.Body.String())
	}
	list := e.do("GET", "/api/v1/api-providers", "")
	if list.Code != 200 || strings.Contains(list.Body.String(), "sk-secret") {
		t.Fatal("list exposed the key or failed", list.Code, list.Body.String())
	}
	var out struct {
		Providers []struct {
			ID     string `json:"id"`
			HasKey bool   `json:"hasKey"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &out); err != nil || len(out.Providers) != 1 || out.Providers[0].ID != "models" || !out.Providers[0].HasKey {
		t.Fatal(list.Body.String(), err)
	}

	// A project can opt in by name without any lease source, and only to an
	// endpoint that exists.
	if code := e.enable(t, "api-models"); code != 201 {
		t.Fatal("API provider opt-in", code)
	}
	if code := e.enable(t, "api-unknown"); code != http.StatusNotFound {
		t.Fatal("opt-in to a missing endpoint", code)
	}
	if code := e.revoke(t, "api-models"); code != 200 {
		t.Fatal("API provider revoke", code)
	}

	if code := e.do("DELETE", "/api/v1/api-providers/models", "", bearer).Code; code != http.StatusForbidden {
		t.Fatal("automation credential deleted an API provider", code)
	}
	// Deleting the endpoint revokes it from every project, so an endpoint
	// added again under the same id starts without any projects.
	if code := e.enable(t, "api-models"); code != 201 {
		t.Fatal("API provider opt-in", code)
	}
	del := e.do("DELETE", "/api/v1/api-providers/models", "")
	if del.Code != http.StatusOK || !strings.Contains(del.Body.String(), `"revokedFrom":["project"]`) {
		t.Fatal("delete", del.Code, del.Body.String())
	}
	e.refresh(t)
	if len(e.obj.Spec.Providers) != 0 {
		t.Fatalf("grant survived the endpoint: %#v", e.obj.Spec.Providers)
	}
	// (The fake client keeps the generation, so both revokes share one record name.)
	if got := e.audits(t, "provider-revoked"); len(got) == 0 || got[len(got)-1]["provider"] != "api-models" {
		t.Fatalf("audit = %#v", got)
	}
	if code := e.do("DELETE", "/api/v1/api-providers/models", "").Code; code != http.StatusNotFound {
		t.Fatal("second delete", code)
	}
}
