package controller

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/apiproviders"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/githubpolicy"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// API-key providers (internal/apiproviders): operator-defined OpenAI-compatible
// endpoints a project opts into with spec.providers entries named "api-<id>".
//
// On every reconciliation the controller reads each opted-in endpoint from
// its Secret in the control namespace and writes:
//   - model-access, key api-providers: base URL, models and the cell's
//     stand-in token, for the worker's clients;
//   - proxy-ca, key api-providers: host, path prefix and stand-in, plus one
//     api-key-<id> key with the real key, for the proxy only;
//   - the endpoint's host into CiliumNetworkPolicy "providers", for the proxy
//     only.
// An endpoint that is missing, has no key, or cannot get a stand-in is left
// out: it fails closed and the rest of the project keeps running. Removing an
// endpoint, or its opt-in, withdraws all of it and restarts the proxy.

// apiState is one reconciliation's decision for a project's API providers.
type apiState struct {
	ids     []string
	worker  []byte
	gateway []byte
	keys    map[string][]byte
	hosts   []string
	// routes is host and path per id, to detect a narrowed route.
	routes map[string]string
}

// splitProviderNames separates brokered provider names from API provider ids.
func splitProviderNames(names []string) (brokered, apiIDs []string) {
	for _, name := range names {
		if id, ok := apiproviders.ParseProviderName(name); ok {
			apiIDs = append(apiIDs, id)
		} else {
			brokered = append(brokered, name)
		}
	}
	slices.Sort(apiIDs)
	return brokered, apiIDs
}

func (r *Reconciler) apiProviderStore() apiproviders.Store {
	return apiproviders.Store{Client: r.Client, Namespace: r.Config.Namespace}
}

// apiCellToken is the cell's stand-in for endpoint id: an HMAC keyed by the
// cell's own token key (cell_tokens.go), so it is stable across reconciles,
// differs per cell and per endpoint, and does not change when the operator
// rotates the real key.
func apiCellToken(key []byte, id string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("glovecell api provider v1"))
	m.Write([]byte{0})
	m.Write([]byte(id))
	return apiproviders.CellTokenPrefix + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// hostReserved reports a host an API provider may not take over, because
// requests there must keep their own checks: any rule of the project's
// effective proxy configuration (generated Git-host rules, the project's
// HTTPS rules including wildcards, profile and reference rules, the reader
// route), a host the proxy may dial at a private address, the brokered
// providers' hosts and GitHub's.
func hostReserved(cfg proxy.Config, host string) bool {
	for _, rule := range cfg.Rules {
		if proxy.RuleHostMatches(strings.ToLower(rule.Host), host) {
			return true
		}
	}
	if slices.Contains(cfg.PrivateHosts, host) || slices.Contains(githubpolicy.Hosts, host) || host == "api.meta.ai" {
		return true
	}
	for _, hosts := range proxy.BrokeredProviders {
		if slices.Contains(hosts, host) {
			return true
		}
	}
	return false
}

// resolveAPIProviders builds the project's API provider state for ids.
func (r *Reconciler) resolveAPIProviders(ctx context.Context, w *api.ProjectWorkspace, ids []string) (*apiState, error) {
	state := &apiState{keys: map[string][]byte{}, routes: map[string]string{}}
	if len(ids) == 0 {
		return state, nil
	}
	var cellKey []byte
	var cellErr error
	worker := map[string]apiproviders.WorkerEntry{}
	gateway := map[string]apiproviders.GatewayEntry{}
	cfg, err := r.policyConfiguration(ctx, w, w.Spec.HTTPS)
	if err != nil {
		return nil, err
	}
	store := r.apiProviderStore()
	type found struct {
		id  string
		ep  apiproviders.Endpoint
		key []byte
	}
	var usable []found
	perHost := map[string]int{}
	for _, id := range ids {
		ep, key, err := store.Get(ctx, id)
		if errors.Is(err, apiproviders.ErrUnavailable) {
			// A failed read is not a revocation: keep everything as it is
			// and retry, instead of withdrawing and restarting the proxy.
			return nil, err
		}
		if err != nil || key == nil {
			status := "no usable API key"
			if err != nil {
				status = err.Error()
			}
			slog.WarnContext(ctx, "API provider unavailable; it stays disabled for this project", "workspace_uid", string(w.UID), "provider", apiproviders.ProviderName(id), "status", status)
			continue
		}
		usable = append(usable, found{id, ep, key})
		perHost[ep.Host()]++
	}
	for _, f := range usable {
		id, ep, key := f.id, f.ep, f.key
		host := ep.Host()
		// Reserved hosts keep their own checks. Two endpoints on one host are
		// both refused: the proxy could not tell which key to send, and a new
		// endpoint must never take over another's host.
		if hostReserved(cfg, host) || perHost[host] > 1 {
			slog.WarnContext(ctx, "API provider host is reserved or shared; it stays disabled for this project", "workspace_uid", string(w.UID), "provider", apiproviders.ProviderName(id), "host", host)
			continue
		}
		if cellKey == nil && cellErr == nil {
			cellKey, cellErr = r.cellTokenKeyFor(ctx, w)
		}
		if cellErr != nil {
			slog.WarnContext(ctx, "cell token key unavailable; API providers stay disabled", "workspace_uid", string(w.UID), "status", cellErr.Error())
			break
		}
		token := apiCellToken(cellKey, id)
		worker[id] = apiproviders.WorkerEntry{BaseURL: ep.BaseURL, Models: ep.Models, DisplayName: ep.DisplayName, Token: token}
		gateway[id] = apiproviders.GatewayEntry{Host: host, PathPrefix: ep.PathPrefix(), CellToken: token}
		state.ids = append(state.ids, id)
		state.keys[id] = apiproviders.MarshalGatewayKey(gateway[id], key)
		state.hosts = append(state.hosts, host)
		state.routes[id] = host + ep.PathPrefix()
	}
	if len(state.ids) == 0 {
		return state, nil
	}
	state.worker, _ = json.Marshal(worker)
	state.gateway, _ = json.Marshal(gateway)
	// Never publish a document the readers would refuse.
	if _, err := apiproviders.ParseWorker(state.worker); err != nil {
		return nil, err
	}
	if _, err := apiproviders.ParseGateway(state.gateway); err != nil {
		return nil, err
	}
	return state, nil
}

// apiProxyData is the proxy-ca content for API providers.
func apiProxyData(state *apiState) map[string][]byte {
	out := map[string][]byte{}
	if state == nil || len(state.ids) == 0 {
		return out
	}
	out[apiproviders.DocumentKey] = state.gateway
	for id, key := range state.keys {
		out[apiproviders.GatewayKeyFile(id)] = key
	}
	return out
}

// isAPIProxyKey reports a proxy-ca key owned by API providers.
func isAPIProxyKey(key string) bool {
	return key == apiproviders.DocumentKey || strings.HasPrefix(key, "api-key-")
}

// syncAPIModelAccess sets or removes the worker's API provider document in
// model-access and keeps every other key.
func (r *Reconciler) syncAPIModelAccess(ctx context.Context, w *api.ProjectWorkspace, doc []byte) error {
	s := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "model-access"}, s)
	if apierrors.IsNotFound(err) {
		if len(doc) == 0 {
			return nil
		}
		if err = r.legacyGrantRevoked(ctx, w); err != nil {
			return err
		}
		l := labels(w)
		l[BrokeredModelAccessLabel] = "brokered"
		s = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "model-access", Namespace: namespace(w), Labels: l}, Data: map[string][]byte{apiproviders.DocumentKey: doc}}
		return r.Create(ctx, s)
	}
	if err != nil {
		return err
	}
	if err = owner(w, s); err != nil {
		return err
	}
	if bytes.Equal(s.Data[apiproviders.DocumentKey], doc) {
		return nil
	}
	if len(doc) == 0 && s.Labels[BrokeredModelAccessLabel] == "brokered" && len(s.Data) == 1 {
		if err = r.Delete(ctx, s); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}
	before := s.DeepCopy()
	if s.Data == nil {
		s.Data = map[string][]byte{}
	}
	if len(doc) == 0 {
		delete(s.Data, apiproviders.DocumentKey)
	} else {
		s.Data[apiproviders.DocumentKey] = doc
	}
	return r.Patch(ctx, s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// syncAPIProxy updates the API provider keys of an existing proxy-ca. It
// reports whether a route was withdrawn or changed, so the proxy must restart
// to close connections opened under the old route.
func (r *Reconciler) syncAPIProxy(ctx context.Context, w *api.ProjectWorkspace, state *apiState) (bool, error) {
	s := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "proxy-ca"}, s)
	if apierrors.IsNotFound(err) {
		return false, nil // objects() creates it with the same content.
	}
	if err != nil {
		return false, err
	}
	if err = owner(w, s); err != nil {
		return false, err
	}
	narrowed := false
	if raw := s.Data[apiproviders.DocumentKey]; len(raw) > 0 {
		before, parseErr := apiproviders.ParseGateway(raw)
		if parseErr != nil {
			narrowed = true
		}
		for id, e := range before {
			if state.routes[id] != e.Host+e.PathPrefix {
				narrowed = true
			}
		}
	}
	want := apiProxyData(state)
	// Once a proxy has read an API provider document, withdrawing the last
	// endpoint leaves an empty one: the runtime health guard treats a
	// document that disappears as tampering.
	if _, had := s.Data[apiproviders.DocumentKey]; had {
		if _, ok := want[apiproviders.DocumentKey]; !ok {
			want[apiproviders.DocumentKey] = []byte("{}")
		}
	}
	changed := false
	for key := range s.Data {
		if isAPIProxyKey(key) {
			if _, keep := want[key]; !keep {
				changed = true
			}
		}
	}
	for key, value := range want {
		if !bytes.Equal(s.Data[key], value) {
			changed = true
		}
	}
	if !changed {
		return narrowed, nil
	}
	for key := range s.Data {
		if isAPIProxyKey(key) {
			delete(s.Data, key)
		}
	}
	if s.Data == nil {
		s.Data = map[string][]byte{}
	}
	for key, value := range want {
		s.Data[key] = value
	}
	// An update carries the read resourceVersion, so it cannot overwrite a
	// concurrent change, and it removes withdrawn keys exactly.
	return narrowed, r.Update(ctx, s)
}

// applyAPIProviders makes the project's API provider documents match ids.
// It returns the state and whether the proxy must restart.
func (r *Reconciler) applyAPIProviders(ctx context.Context, w *api.ProjectWorkspace, ids []string) (*apiState, bool, error) {
	state, err := r.resolveAPIProviders(ctx, w, ids)
	if err != nil {
		return nil, false, err
	}
	if err = r.syncAPIModelAccess(ctx, w, state.worker); err != nil {
		return nil, false, err
	}
	narrowed, err := r.syncAPIProxy(ctx, w, state)
	if err != nil {
		return nil, false, err
	}
	return state, narrowed, nil
}

// validateAPIProviderGrant is the static check for one "api-<id>" opt-in.
func validateAPIProviderGrant(p api.ProviderGrant) error {
	if _, ok := apiproviders.ParseProviderName(p.Name); !ok {
		return errors.New("invalid API provider name")
	}
	if p.ProviderClassName != "" {
		return errors.New("API providers do not use provider classes; remove providerClassName")
	}
	return nil
}
