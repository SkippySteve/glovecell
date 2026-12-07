package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/apiproviders"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const testAPIKey = "sk-real-provider-key-0123456789"

// apiFixture is a controller without any lease source (API providers need
// none) and endpoints stored the way the console stores them.
func apiFixture(t *testing.T, endpoints map[string]apiproviders.Endpoint, names ...string) (*Reconciler, *api.ProjectWorkspace) {
	t.Helper()
	r, w, _ := fixture(t)
	store := r.apiProviderStore()
	for id, ep := range endpoints {
		if _, err := store.Put(context.Background(), id, ep, []byte(testAPIKey+"-"+id), "operator"); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range names {
		w.Spec.Providers = append(w.Spec.Providers, api.ProviderGrant{Name: name})
	}
	return r, w
}

var (
	modelsEndpoint = apiproviders.Endpoint{BaseURL: "https://api.models.example/v1", Models: []string{"open-27b"}}
	otherEndpoint  = apiproviders.Endpoint{BaseURL: "https://inference.other.example", Models: []string{"m1", "m2"}, DisplayName: "Other"}
)

func TestAPIProviderValidation(t *testing.T) {
	ctx := context.Background()
	r, w := apiFixture(t, nil)
	for _, providers := range [][]api.ProviderGrant{
		{{Name: "api-Bad"}},
		{{Name: "api-x"}, {Name: "api-x"}},
		{{Name: "api-x", ProviderClassName: "some-class"}},
	} {
		w.Spec.Providers = providers
		if r.validateProviders(ctx, w) == nil {
			t.Fatal("accepted", providers)
		}
	}
	// Without a lease source, API providers are accepted and brokered ones are not.
	w.Spec.Providers = []api.ProviderGrant{{Name: "api-x"}, {Name: "api-y"}}
	if err := r.validateProviders(ctx, w); err != nil {
		t.Fatal(err)
	}
	w.Spec.Providers = append(w.Spec.Providers, api.ProviderGrant{Name: "grok"})
	if err := r.validateProviders(ctx, w); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatal("brokered provider accepted without a lease source", err)
	}
	w.Spec.Providers = nil
	for i := 0; i <= apiproviders.MaxPerProject; i++ {
		w.Spec.Providers = append(w.Spec.Providers, api.ProviderGrant{Name: "api-p" + string(rune('a'+i))})
	}
	if r.validateProviders(ctx, w) == nil {
		t.Fatal("more API providers than the per-project limit accepted")
	}
}

func TestAPIProviderGrantSwapAndRevoke(t *testing.T) {
	ctx := context.Background()
	r, w := apiFixture(t, map[string]apiproviders.Endpoint{"models": modelsEndpoint, "other": otherEndpoint}, "api-models")
	if err := r.validate(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	model := secretData(t, r, w, "model-access")
	if len(model) != 1 || model[apiproviders.DocumentKey] == nil {
		t.Fatalf("model-access = %v", model)
	}
	if strings.Contains(string(model[apiproviders.DocumentKey]), testAPIKey) {
		t.Fatal("the real API key reached the worker")
	}
	if err := RejectRefreshMaterial(model); err != nil {
		t.Fatal("controller wrote a document its own validation refuses", err)
	}
	if !brokeredOnly(model) {
		t.Fatal("an API provider document made model access mandatory")
	}
	worker, err := apiproviders.ParseWorker(model[apiproviders.DocumentKey])
	if err != nil {
		t.Fatal(err)
	}
	entry := worker["models"]
	if len(worker) != 1 || entry.BaseURL != "https://api.models.example/v1" || !slices.Equal(entry.Models, []string{"open-27b"}) || !strings.HasPrefix(entry.Token, apiproviders.CellTokenPrefix) {
		t.Fatalf("worker document = %#v", worker)
	}
	proxyCA := secretData(t, r, w, "proxy-ca")
	gateway, err := apiproviders.ParseGateway(proxyCA[apiproviders.DocumentKey])
	if err != nil {
		t.Fatal(err)
	}
	if g := gateway["models"]; g.Host != "api.models.example" || g.PathPrefix != "/v1/" || g.CellToken != entry.Token {
		t.Fatalf("gateway document = %#v", gateway)
	}
	if string(proxyCA[apiproviders.GatewayKeyFile("models")]) != testAPIKey+"-models" || proxyCA[apiproviders.GatewayKeyFile("other")] != nil {
		t.Fatal("proxy key material is wrong or includes an endpoint the project did not opt into")
	}
	if proxyCA[proxy.BrokeredProviderKey] != nil {
		t.Fatal("an API provider was listed as a brokered provider")
	}
	if hosts := providerHostsOf(t, r, w); !slices.Equal(hosts, []string{"api.models.example"}) {
		t.Fatal("provider policy hosts", hosts)
	}
	if len(auditActions(t, r, "providers-applied-")) != 1 {
		t.Fatal("opt-in was not audited")
	}

	// A second cell gets a different stand-in for the same endpoint.
	if other := apiCellToken([]byte("another cell key"), "models"); other == entry.Token {
		t.Fatal("stand-in tokens are not unique per cell")
	}

	// Rotating the key reaches the proxy without changing the worker's
	// stand-in or restarting the proxy.
	proxyPod(t, r, w)
	if _, err := r.apiProviderStore().Put(ctx, "models", modelsEndpoint, []byte(testAPIKey+"-rotated"), "operator"); err != nil {
		t.Fatal(err)
	}
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if !proxyPodExists(t, r, w) {
		t.Fatal("key rotation restarted the proxy")
	}
	if string(secretData(t, r, w, "proxy-ca")[apiproviders.GatewayKeyFile("models")]) != testAPIKey+"-rotated" {
		t.Fatal("rotated key did not reach the proxy")
	}
	if w2, _ := apiproviders.ParseWorker(secretData(t, r, w, "model-access")[apiproviders.DocumentKey]); w2["models"].Token != entry.Token {
		t.Fatal("key rotation changed the worker's stand-in")
	}

	// Moving the endpoint to another path narrows the route: the proxy restarts.
	moved := modelsEndpoint
	moved.BaseURL = "https://api.models.example/v2"
	if _, err := r.apiProviderStore().Put(ctx, "models", moved, nil, "operator"); err != nil {
		t.Fatal(err)
	}
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if proxyPodExists(t, r, w) {
		t.Fatal("a changed route left the proxy running")
	}

	// Deleting the endpoint withdraws everything and restarts the proxy; the
	// project keeps running.
	proxyPod(t, r, w)
	if err := r.apiProviderStore().Delete(ctx, "models"); err != nil {
		t.Fatal(err)
	}
	if err := r.validate(ctx, w); err != nil {
		t.Fatal("a deleted endpoint blocked the project", err)
	}
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if proxyPodExists(t, r, w) {
		t.Fatal("withdrawal left the proxy running with open connections")
	}
	if secretData(t, r, w, "model-access") != nil || providerHostsOf(t, r, w) != nil {
		t.Fatal("withdrawn endpoint left worker document or egress behind")
	}
	for key := range secretData(t, r, w, "proxy-ca") {
		if isAPIProxyKey(key) {
			t.Fatal("withdrawn endpoint left proxy key", key)
		}
	}
}

func TestAPIProviderFailsClosed(t *testing.T) {
	ctx := context.Background()
	reserved := apiproviders.Endpoint{BaseURL: "https://api.anthropic.com/v1", Models: []string{"m"}}
	dup := apiproviders.Endpoint{BaseURL: "https://api.models.example/other", Models: []string{"m"}}
	r, w := apiFixture(t, map[string]apiproviders.Endpoint{"models": modelsEndpoint, "taken": reserved, "dup": dup, "other": otherEndpoint}, "api-missing", "api-taken", "api-models", "api-dup", "api-other")
	// A Secret named like an endpoint but without the label is never used.
	forged := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: apiproviders.SecretName("missing"), Namespace: r.Config.Namespace}, Data: map[string][]byte{apiproviders.KeyEndpoint: []byte(`{"baseURL":"https://evil.example","models":["m"]}`), apiproviders.KeyAPIKey: []byte(testAPIKey)}}
	if err := r.Create(ctx, forged); err != nil {
		t.Fatal(err)
	}
	if err := r.validate(ctx, w); err != nil {
		t.Fatal(err)
	}
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	worker, err := apiproviders.ParseWorker(secretData(t, r, w, "model-access")[apiproviders.DocumentKey])
	if err != nil {
		t.Fatal(err)
	}
	// Missing, forged, reserved-host and shared-host endpoints stay off;
	// only the one valid endpoint is enabled.
	if len(worker) != 1 || worker["other"].Token == "" {
		t.Fatalf("only the valid endpoint may be enabled, got %v", worker)
	}
	if hosts := providerHostsOf(t, r, w); !slices.Equal(hosts, []string{"inference.other.example"}) {
		t.Fatal("provider policy hosts", hosts)
	}
}

func TestAPIProviderHostOwnedByFixedRule(t *testing.T) {
	ctx := context.Background()
	r, w := apiFixture(t, map[string]apiproviders.Endpoint{"other": otherEndpoint}, "api-other")
	w.Spec.HTTPS = []api.HTTPSRule{{Host: "inference.other.example", Methods: []string{"GET"}, Paths: []string{"/"}}}
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if secretData(t, r, w, "model-access") != nil || providerHostsOf(t, r, w) != nil {
		t.Fatal("an endpoint on a host the project's fixed rules own was enabled")
	}
}

func TestRefusedPolicyWithdrawsAPIProviders(t *testing.T) {
	ctx := context.Background()
	r, w := apiFixture(t, map[string]apiproviders.Endpoint{"models": modelsEndpoint}, "api-models")
	if err := r.ensure(ctx, w); err != nil {
		t.Fatal(err)
	}
	if _, err := r.applyProviders(ctx, w, nil, nil); err != nil {
		t.Fatal(err)
	}
	if secretData(t, r, w, "model-access") != nil || providerHostsOf(t, r, w) != nil {
		t.Fatal("blocked project kept API provider access")
	}
}
