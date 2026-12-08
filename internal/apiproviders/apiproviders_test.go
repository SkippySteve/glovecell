package apiproviders

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNormalize(t *testing.T) {
	got, err := Endpoint{BaseURL: " https://API.Example.com:443/v1/ ", Models: []string{"b", "a", "b"}, DisplayName: " Example "}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if got.BaseURL != "https://api.example.com/v1" || !slices.Equal(got.Models, []string{"a", "b"}) || got.DisplayName != "Example" {
		t.Fatalf("normalized = %#v", got)
	}
	if got.Host() != "api.example.com" || got.PathPrefix() != "/v1/" {
		t.Fatal(got.Host(), got.PathPrefix())
	}
	root, _ := Endpoint{BaseURL: "https://api.example.com", Models: []string{"m"}}.Normalize()
	if root.PathPrefix() != "/" {
		t.Fatal("root prefix", root.PathPrefix())
	}
	for _, bad := range []string{
		"http://api.example.com/v1",
		"https://user:pass@api.example.com/v1",
		"https://api.example.com/v1?key=x",
		"https://api.example.com/v1#x",
		"https://api.example.com:8443/v1",
		"https://10.0.0.5/v1",
		"https://[fd00::1]/v1",
		"https://localhost/v1",
		"https://models/v1",
		"https://llm.svc.cluster.local/v1",
		"https://box.internal/v1",
		"https://nas.lan/v1",
		"https://api.example.com/v1/../admin",
		"https://api.example.com/v1/%2e%2e",
		"https://api.example.com//v1",
		"ftp://api.example.com",
		"",
	} {
		if _, err := (Endpoint{BaseURL: bad, Models: []string{"m"}}).Normalize(); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, models := range [][]string{nil, {""}, {"has space"}, {"-leading"}, make([]string, MaxModels+1)} {
		if _, err := (Endpoint{BaseURL: "https://api.example.com", Models: models}).Normalize(); err == nil {
			t.Errorf("accepted models %q", models)
		}
	}
}

func TestIDsAndKeys(t *testing.T) {
	for _, id := range []string{"a", "my-provider", strings.Repeat("a", 30)} {
		if ValidID(id) != nil {
			t.Error("refused", id)
		}
		if got, ok := ParseProviderName(ProviderName(id)); !ok || got != id {
			t.Error("round trip", id)
		}
	}
	for _, id := range []string{"", "A", "-a", "a-", "a_b", strings.Repeat("a", 31)} {
		if ValidID(id) == nil {
			t.Error("accepted", id)
		}
	}
	if _, ok := ParseProviderName("grok"); ok {
		t.Fatal("brokered name parsed as an API provider")
	}
	if ValidKey([]byte("sk-0123456789")) != nil || ValidKey([]byte("short")) == nil || ValidKey([]byte("has a space in it")) == nil || ValidKey([]byte("line\nbreak-0123")) == nil {
		t.Fatal("key validation")
	}
}

func TestDocuments(t *testing.T) {
	token := CellTokenPrefix + "0123456789abcdefghij"
	worker := `{"x":{"baseURL":"https://api.example.com/v1","models":["m"],"token":"` + token + `"}}`
	if _, err := ParseWorker([]byte(worker)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"x":{"baseURL":"https://api.example.com/v1","models":["m"],"token":"sk-real-key-0123456789"}}`,
		`{"x":{"baseURL":"https://api.example.com/v1/","models":["m"],"token":"` + token + `"}}`,
		`{"x":{"baseURL":"https://api.example.com/v1","models":["m"],"token":"` + token + `","apiKey":"k"}}`,
		`{"X":{"baseURL":"https://api.example.com/v1","models":["m"],"token":"` + token + `"}}`,
		worker + `{}`,
	} {
		if _, err := ParseWorker([]byte(bad)); err == nil {
			t.Errorf("worker accepted %s", bad)
		}
	}
	gateway := `{"x":{"host":"api.example.com","pathPrefix":"/v1/","cellToken":"` + token + `"}}`
	if _, err := ParseGateway([]byte(gateway)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"x":{"host":"api.example.com","pathPrefix":"/v1","cellToken":"` + token + `"}}`,
		`{"x":{"host":"api.example.com","pathPrefix":"/v1/../","cellToken":"` + token + `"}}`,
		`{"x":{"host":"API.example.com","pathPrefix":"/","cellToken":"` + token + `"}}`,
		`{"x":{"host":"10.1.1.1","pathPrefix":"/","cellToken":"` + token + `"}}`,
		`{"x":{"host":"a.example.com","pathPrefix":"/","cellToken":"` + token + `"},"y":{"host":"a.example.com","pathPrefix":"/v2/","cellToken":"` + token + `"}}`,
	} {
		if _, err := ParseGateway([]byte(bad)); err == nil {
			t.Errorf("gateway accepted %s", bad)
		}
	}
}

func TestGatewayKeyBinding(t *testing.T) {
	route := GatewayEntry{Host: "api.example.com", PathPrefix: "/v1/"}
	raw := MarshalGatewayKey(route, []byte("sk-0123456789"))
	if key, err := ParseGatewayKey(raw, route); err != nil || string(key) != "sk-0123456789" {
		t.Fatal(string(key), err)
	}
	for name, other := range map[string]GatewayEntry{
		"host": {Host: "evil.example", PathPrefix: "/v1/"},
		"path": {Host: "api.example.com", PathPrefix: "/"},
	} {
		if _, err := ParseGatewayKey(raw, other); err == nil {
			t.Errorf("%s: a key bound to another route was accepted", name)
		}
	}
	for _, bad := range []string{"sk-0123456789", "", `{"host":"api.example.com","pathPrefix":"/v1/","key":""}`, string(raw) + "{}"} {
		if _, err := ParseGatewayKey([]byte(bad), route); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func testStore(t *testing.T, objects ...*corev1.Secret) Store {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme)
	for _, o := range objects {
		b = b.WithObjects(o)
	}
	return Store{Client: b.Build(), Namespace: "control"}
}

func TestStore(t *testing.T) {
	ctx := context.Background()
	st := testStore(t,
		// Not labelled: never an endpoint, even with a matching name.
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SecretName("forged"), Namespace: "control"}, Data: map[string][]byte{KeyEndpoint: []byte(`{"baseURL":"https://evil.example","models":["m"]}`), KeyAPIKey: []byte("sk-0123456789")}},
		// Labelled with another id: refused.
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SecretName("one"), Namespace: "control", Labels: map[string]string{Label: "two"}}, Data: map[string][]byte{KeyEndpoint: []byte(`{"baseURL":"https://evil.example","models":["m"]}`), KeyAPIKey: []byte("sk-0123456789")}},
		// Some other controller Secret.
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: SecretName("ledger"), Namespace: "control"}, Data: map[string][]byte{"token": []byte("x")}},
	)
	ep := Endpoint{BaseURL: "https://api.example.com/v1", Models: []string{"m"}}
	if _, err := st.Put(ctx, "new", ep, nil, "op"); err == nil {
		t.Fatal("new endpoint saved without a key")
	}
	rec, err := st.Put(ctx, "new", ep, []byte("sk-0123456789"), "op")
	if err != nil || !rec.HasKey || rec.UpdatedBy != "op" {
		t.Fatal(rec, err)
	}
	raw, _ := json.Marshal(rec)
	if strings.Contains(string(raw), "sk-0123456789") {
		t.Fatal("a record exposed the key")
	}
	// Updating without a key keeps it; with a key replaces it.
	ep.Models = []string{"m", "n"}
	if _, err := st.Put(ctx, "new", ep, nil, "op2"); err != nil {
		t.Fatal(err)
	}
	if got, key, err := st.Get(ctx, "new"); err != nil || string(key) != "sk-0123456789" || len(got.Models) != 2 {
		t.Fatal(got, string(key), err)
	}
	if _, err := st.Put(ctx, "new", ep, []byte("sk-rotated-123"), "op"); err != nil {
		t.Fatal(err)
	}
	if _, key, _ := st.Get(ctx, "new"); string(key) != "sk-rotated-123" {
		t.Fatal("key not replaced")
	}
	// Moving the base URL to another host or path needs the key again, so a
	// key is never sent somewhere it was not entered for.
	for _, moved := range []string{"https://evil.example/v1", "https://api.example.com/v2"} {
		if _, err := st.Put(ctx, "new", Endpoint{BaseURL: moved, Models: []string{"m"}}, nil, "op"); !errors.Is(err, ErrKeyRequired) {
			t.Fatalf("%s: %v", moved, err)
		}
	}
	if got, _, _ := st.Get(ctx, "new"); got.BaseURL != "https://api.example.com/v1" {
		t.Fatal("a refused move was saved:", got.BaseURL)
	}
	if _, err := st.Put(ctx, "new", Endpoint{BaseURL: "https://api.example.com/v2", Models: []string{"m"}}, []byte("sk-v2-key-123"), "op"); err != nil {
		t.Fatal("move with a new key:", err)
	}
	// A Secret with the endpoint's name that is not an endpoint is never overwritten.
	if _, err := st.Put(ctx, "forged", ep, []byte("sk-0123456789"), "op"); err == nil {
		t.Fatal("overwrote an unlabelled Secret")
	}
	for _, id := range []string{"forged", "one", "ledger"} {
		if _, _, err := st.Get(ctx, id); err == nil {
			t.Error("read a non-endpoint Secret as endpoint", id)
		}
	}
	list, err := st.List(ctx)
	if err != nil || len(list) != 1 || list[0].ID != "new" {
		t.Fatal("list", list, err)
	}
	if err := st.Delete(ctx, "forged"); !errors.Is(err, ErrNotFound) {
		t.Fatal("deleted an unlabelled Secret", err)
	}
	if err := st.Delete(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Get(ctx, "new"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}
