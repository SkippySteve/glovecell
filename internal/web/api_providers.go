package web

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/apiproviders"
)

// API-key providers (internal/apiproviders): the operator's OpenAI-compatible
// endpoints. Anyone signed in to the console may list them; the list never
// includes a key. Adding, changing and deleting one needs a signed-in OIDC
// operator, like LAN and provider grants, because each endpoint is new
// egress for every project that opts in.

func (s *Server) apiProviders() apiproviders.Store {
	return apiproviders.Store{Client: s.Client, Namespace: s.Namespace}
}

// apiProviderOperator admits only a signed-in OIDC operator.
func apiProviderOperator(w http.ResponseWriter, r *http.Request) (string, bool) {
	method, _ := r.Context().Value(authKey{}).(string)
	actor, _ := r.Context().Value(actorKey{}).(string)
	if method != "oidc" || actor == "" {
		http.Error(w, "API providers need a signed-in OIDC operator; automation and static credentials cannot change them", http.StatusForbidden)
		return "", false
	}
	return actor, true
}

func (s *Server) listAPIProviders(w http.ResponseWriter, r *http.Request) {
	list, err := s.apiProviders().List(r.Context())
	if err != nil {
		http.Error(w, "API providers unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"providers": list})
}

// putAPIProvider creates or replaces one endpoint. apiKey is write-only: it
// is required for a new endpoint and, when omitted, keeps the stored key.
func (s *Server) putAPIProvider(w http.ResponseWriter, r *http.Request) {
	actor, ok := apiProviderOperator(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := apiproviders.ValidID(id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var request struct {
		BaseURL     string   `json:"baseURL"`
		Models      []string `json:"models"`
		DisplayName string   `json:"displayName"`
		APIKey      *string  `json:"apiKey"`
	}
	if decode(w, r, &request) != nil {
		http.Error(w, "baseURL, models and (for a new provider) apiKey required", http.StatusBadRequest)
		return
	}
	var key []byte
	if request.APIKey != nil {
		key = []byte(*request.APIKey)
	}
	rec, err := s.apiProviders().Put(r.Context(), id, apiproviders.Endpoint{BaseURL: request.BaseURL, Models: request.Models, DisplayName: request.DisplayName}, key, actor)
	if err != nil {
		// Store errors are written for operators and never contain the key.
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	slog.InfoContext(r.Context(), "API provider saved", "provider", apiproviders.ProviderName(id), "host", rec.Host(), "models", len(rec.Models), "key_changed", key != nil, "actor", actor)
	writeJSON(w, rec)
}

func (s *Server) deleteAPIProvider(w http.ResponseWriter, r *http.Request) {
	actor, ok := apiProviderOperator(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if err := apiproviders.ValidID(id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Revoke every project's grant first, so an endpoint added later under
	// the same id starts with no projects. A failure leaves the endpoint in
	// place and the delete can simply be retried.
	revoked, err := s.revokeAPIGrants(r.Context(), apiproviders.ProviderName(id), actor)
	if err != nil {
		slog.WarnContext(r.Context(), "API provider grants not revoked", "provider", apiproviders.ProviderName(id), "error", err.Error())
		http.Error(w, "could not revoke this provider from every project; nothing was deleted, retry", http.StatusConflict)
		return
	}
	err = s.apiProviders().Delete(r.Context(), id)
	switch {
	case errors.Is(err, apiproviders.ErrNotFound) && len(revoked) == 0:
		http.Error(w, "API provider not found", http.StatusNotFound)
		return
	case err != nil && !errors.Is(err, apiproviders.ErrNotFound):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	slog.InfoContext(r.Context(), "API provider deleted", "provider", apiproviders.ProviderName(id), "revoked_from", len(revoked), "actor", actor)
	writeJSON(w, map[string]any{"deleted": id, "revokedFrom": revoked})
}

// revokeAPIGrants removes grant name from every project that has it, with
// the same audit record as a revoke on the project page.
func (s *Server) revokeAPIGrants(ctx context.Context, name, actor string) ([]string, error) {
	list := &api.ProjectWorkspaceList{}
	if err := s.Client.List(ctx, list, client.InNamespace(s.Namespace)); err != nil {
		return nil, err
	}
	revoked := []string{}
	for i := range list.Items {
		if !slices.ContainsFunc(list.Items[i].Spec.Providers, func(p api.ProviderGrant) bool { return p.Name == name }) {
			continue
		}
		key := client.ObjectKeyFromObject(&list.Items[i])
		var obj *api.ProjectWorkspace
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			obj = &api.ProjectWorkspace{}
			if err := s.Client.Get(ctx, key, obj); err != nil {
				return err
			}
			obj.Spec.Providers = slices.DeleteFunc(obj.Spec.Providers, func(p api.ProviderGrant) bool { return p.Name == name })
			if len(obj.Spec.Providers) == 0 {
				obj.Spec.Providers = nil
			}
			if obj.Annotations == nil {
				obj.Annotations = map[string]string{}
			}
			obj.Annotations["projects.agentwork.dev/requested-by"] = actor
			return s.Client.Update(ctx, obj)
		})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return revoked, err
		}
		if err := s.providerAudit(ctx, obj, "provider-revoked", name, actor); err != nil {
			return revoked, err
		}
		revoked = append(revoked, obj.Name)
	}
	return revoked, nil
}
