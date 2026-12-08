// Package apiproviders holds the operator's API-key model providers: any
// number of OpenAI-compatible endpoints, each with its own base URL, model
// list and API key.
//
// The operator adds them through the controller's API. Each one is a Secret
// in the control namespace, which only the controller reads. A project opts in
// with a spec.providers entry named "api-<id>". The controller then gives the
// project's proxy the key and the endpoint's host and path, and gives the
// worker only the base URL, the model names and a stand-in token unique to the
// cell. The proxy admits requests to that host under that path only when they
// carry the stand-in, and replaces it with the real key on the way out. The key
// never enters the worker.
package apiproviders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// ProviderPrefix starts the spec.providers name of an API-key provider.
	ProviderPrefix = "api-"
	// SecretPrefix starts the name of each endpoint's Secret.
	SecretPrefix = "api-provider-"
	// Label marks an endpoint Secret; its value is the endpoint id. Only
	// Secrets with this label and the matching name are ever read as
	// endpoints, so no other Secret can be turned into one.
	Label = "projects.agentwork.dev/api-provider"
	// KeyEndpoint and KeyAPIKey are the endpoint Secret's two keys.
	KeyEndpoint = "endpoint.json"
	KeyAPIKey   = "api-key"
	// UpdatedByAnnotation and UpdatedAtAnnotation record the last change.
	UpdatedByAnnotation = "projects.agentwork.dev/updated-by"
	UpdatedAtAnnotation = "projects.agentwork.dev/updated-at"

	// MaxModels bounds an endpoint's model list.
	MaxModels = 32
	// MaxEndpoints bounds how many endpoints one controller keeps.
	MaxEndpoints = 64
	maxKey       = 4096
	minKey       = 8
)

var (
	idPattern    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,28}[a-z0-9])?$`)
	modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)
	labelPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

// ErrNotFound reports an endpoint that does not exist.
var ErrNotFound = errors.New("API provider not found")

// Endpoint is an endpoint's non-secret settings.
type Endpoint struct {
	// BaseURL is the OpenAI-compatible API root, such as
	// https://api.example.com/v1. HTTPS on port 443 only.
	BaseURL string `json:"baseURL"`
	// Models are the model names offered to the project's agents.
	Models []string `json:"models"`
	// DisplayName is shown in clients; the id is used when empty.
	DisplayName string `json:"displayName,omitempty"`
}

// ValidID checks an endpoint id: a DNS label of at most 30 characters, so
// that "api-<id>" and "api-provider-<id>" stay valid Kubernetes names.
func ValidID(id string) error {
	if !idPattern.MatchString(id) {
		return errors.New("API provider id must be 1-30 lowercase letters, digits or hyphens, starting and ending with a letter or digit")
	}
	return nil
}

// ProviderName is the spec.providers name for endpoint id.
func ProviderName(id string) string { return ProviderPrefix + id }

// ParseProviderName returns the endpoint id of an "api-<id>" provider name.
func ParseProviderName(name string) (string, bool) {
	id, ok := strings.CutPrefix(name, ProviderPrefix)
	if !ok || ValidID(id) != nil {
		return "", false
	}
	return id, true
}

// SecretName is the name of endpoint id's Secret.
func SecretName(id string) string { return SecretPrefix + id }

// blockedSuffixes are names that resolve inside a cluster or a LAN. The
// project proxy also refuses private addresses at connect time; this check
// gives the operator an early, clear refusal.
var blockedSuffixes = []string{".local", ".localhost", ".internal", ".lan", ".home", ".arpa", ".svc", ".cluster.local", ".localdomain"}

// Normalize checks an endpoint and returns it in canonical form: lowercase
// host, no trailing slash, sorted unique models.
func (e Endpoint) Normalize() (Endpoint, error) {
	raw := strings.TrimSpace(e.BaseURL)
	if raw == "" || len(raw) > 512 {
		return Endpoint{}, errors.New("baseURL is required and at most 512 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return Endpoint{}, errors.New("baseURL must be a plain https URL without credentials, query or fragment")
	}
	if p := u.Port(); p != "" && p != "443" {
		return Endpoint{}, errors.New("baseURL must use port 443")
	}
	host := strings.ToLower(u.Hostname())
	if err := publicHostname(host); err != nil {
		return Endpoint{}, err
	}
	path := u.EscapedPath()
	if strings.Contains(path, "%") || strings.Contains(path, "//") {
		return Endpoint{}, errors.New("baseURL path must not contain escapes or empty segments")
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return Endpoint{}, errors.New("baseURL path must not contain dot segments")
		}
	}
	path = strings.TrimSuffix(path, "/")
	out := Endpoint{BaseURL: "https://" + host + path, DisplayName: strings.TrimSpace(e.DisplayName)}
	if len(out.DisplayName) > 64 || strings.ContainsAny(out.DisplayName, "\r\n\t\x00") {
		return Endpoint{}, errors.New("displayName must be one line of at most 64 characters")
	}
	if len(e.Models) == 0 || len(e.Models) > MaxModels {
		return Endpoint{}, fmt.Errorf("list between 1 and %d models", MaxModels)
	}
	for _, m := range e.Models {
		m = strings.TrimSpace(m)
		if !modelPattern.MatchString(m) {
			return Endpoint{}, fmt.Errorf("invalid model name %q", m)
		}
		if !slices.Contains(out.Models, m) {
			out.Models = append(out.Models, m)
		}
	}
	sort.Strings(out.Models)
	return out, nil
}

// publicHostname refuses IP literals, single-label names and names that
// resolve inside a cluster or LAN.
func publicHostname(host string) error {
	if host == "" || len(host) > 253 {
		return errors.New("baseURL needs a host name")
	}
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		return errors.New("baseURL must use a public host name, not an IP address")
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return errors.New("baseURL must use a fully qualified public host name")
	}
	for _, l := range labels {
		if !labelPattern.MatchString(l) {
			return errors.New("baseURL host name is not a valid DNS name")
		}
	}
	if host == "localhost" || slices.ContainsFunc(blockedSuffixes, func(s string) bool { return strings.HasSuffix(host, s) }) {
		return errors.New("baseURL must be a public host, not a cluster or LAN name")
	}
	return nil
}

// Host is the endpoint's host name. Call it on a normalized endpoint.
func (e Endpoint) Host() string {
	u, _ := url.Parse(e.BaseURL)
	return u.Hostname()
}

// PathPrefix is the path every admitted request must stay under: the base
// path with a trailing slash, or "/" for an endpoint at the host root.
func (e Endpoint) PathPrefix() string {
	u, _ := url.Parse(e.BaseURL)
	return strings.TrimSuffix(u.EscapedPath(), "/") + "/"
}

// ValidKey checks an API key: printable ASCII without spaces, so it can only
// ever be used as one bearer token.
func ValidKey(key []byte) error {
	if len(key) < minKey || len(key) > maxKey {
		return fmt.Errorf("API key must be %d to %d characters", minKey, maxKey)
	}
	for _, c := range key {
		if c < 33 || c > 126 {
			return errors.New("API key must be printable ASCII without spaces")
		}
	}
	return nil
}

// Record is one stored endpoint as the API shows it. It never carries the key.
type Record struct {
	ID string `json:"id"`
	Endpoint
	HasKey    bool       `json:"hasKey"`
	UpdatedBy string     `json:"updatedBy,omitempty"`
	UpdatedAt *time.Time `json:"updatedAt,omitempty"`
}

// Store reads and writes endpoint Secrets in the control namespace.
type Store struct {
	Client    client.Client
	Namespace string
}

// decode turns one endpoint Secret into its id, endpoint and key. A Secret
// whose label, name or content do not match fails: it is never used.
func decode(s *corev1.Secret) (string, Endpoint, []byte, error) {
	id := s.Labels[Label]
	if ValidID(id) != nil || s.Name != SecretName(id) {
		return "", Endpoint{}, nil, errors.New("API provider Secret name and label disagree")
	}
	var ep Endpoint
	if err := json.Unmarshal(s.Data[KeyEndpoint], &ep); err != nil {
		return "", Endpoint{}, nil, errors.New("API provider endpoint is invalid")
	}
	norm, err := ep.Normalize()
	if err != nil {
		return "", Endpoint{}, nil, err
	}
	key := s.Data[KeyAPIKey]
	if ValidKey(key) != nil {
		key = nil
	}
	return id, norm, key, nil
}

func record(id string, ep Endpoint, key []byte, s *corev1.Secret) Record {
	r := Record{ID: id, Endpoint: ep, HasKey: key != nil, UpdatedBy: s.Annotations[UpdatedByAnnotation]}
	if t, err := time.Parse(time.RFC3339, s.Annotations[UpdatedAtAnnotation]); err == nil {
		r.UpdatedAt = &t
	}
	return r
}

// List returns every valid endpoint, sorted by id. Invalid Secrets are
// skipped, so one broken entry cannot hide the others.
func (st Store) List(ctx context.Context) ([]Record, error) {
	var list corev1.SecretList
	if err := st.Client.List(ctx, &list, client.InNamespace(st.Namespace), client.HasLabels{Label}); err != nil {
		return nil, errors.New("API providers unavailable")
	}
	out := []Record{}
	for i := range list.Items {
		id, ep, key, err := decode(&list.Items[i])
		if err != nil {
			continue
		}
		out = append(out, record(id, ep, key, &list.Items[i]))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Get returns one endpoint and its key. The key is nil when none is stored.
func (st Store) Get(ctx context.Context, id string) (Endpoint, []byte, error) {
	if err := ValidID(id); err != nil {
		return Endpoint{}, nil, err
	}
	var s corev1.Secret
	err := st.Client.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: SecretName(id)}, &s)
	if apierrors.IsNotFound(err) {
		return Endpoint{}, nil, ErrNotFound
	}
	if err != nil {
		return Endpoint{}, nil, ErrUnavailable
	}
	gotID, ep, key, err := decode(&s)
	if err != nil {
		return Endpoint{}, nil, err
	}
	if gotID != id {
		return Endpoint{}, nil, ErrNotFound
	}
	return ep, key, nil
}

// ErrUnavailable is a failed read, as opposed to a missing endpoint.
var ErrUnavailable = errors.New("API provider unavailable")

// ErrKeyRequired refuses a base URL change that would reuse the stored key.
var ErrKeyRequired = errors.New("the base URL moved to another host or path; send the API key again")

// Put creates or updates endpoint id. A nil key keeps the stored key; a new
// endpoint needs one.
func (st Store) Put(ctx context.Context, id string, ep Endpoint, key []byte, actor string) (Record, error) {
	if err := ValidID(id); err != nil {
		return Record{}, err
	}
	norm, err := ep.Normalize()
	if err != nil {
		return Record{}, err
	}
	if key != nil {
		if err := ValidKey(key); err != nil {
			return Record{}, err
		}
	}
	raw, _ := json.Marshal(norm)
	now := time.Now().UTC().Truncate(time.Second)
	annotations := map[string]string{UpdatedByAnnotation: actor, UpdatedAtAnnotation: now.Format(time.RFC3339)}
	var s corev1.Secret
	err = st.Client.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: SecretName(id)}, &s)
	if apierrors.IsNotFound(err) {
		if key == nil {
			return Record{}, errors.New("a new API provider needs its API key")
		}
		var list corev1.SecretList
		if err := st.Client.List(ctx, &list, client.InNamespace(st.Namespace), client.HasLabels{Label}); err != nil {
			return Record{}, errors.New("API providers unavailable")
		}
		if len(list.Items) >= MaxEndpoints {
			return Record{}, fmt.Errorf("at most %d API providers", MaxEndpoints)
		}
		s = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: SecretName(id), Namespace: st.Namespace, Labels: map[string]string{Label: id}, Annotations: annotations},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{KeyEndpoint: raw, KeyAPIKey: key},
		}
		if err := st.Client.Create(ctx, &s); err != nil {
			return Record{}, errors.New("API provider could not be saved")
		}
		return record(id, norm, key, &s), nil
	}
	if err != nil {
		return Record{}, errors.New("API provider unavailable")
	}
	if s.Labels[Label] != id {
		return Record{}, errors.New("a Secret with this name exists and is not an API provider")
	}
	// The stored key belongs to the stored endpoint's origin and path: moving
	// the endpoint to another host or path needs the key again, so a typo or
	// a new vendor never receives the old vendor's key.
	if key == nil {
		_, old, _, decodeErr := decode(&s)
		if decodeErr != nil || old.Host() != norm.Host() || old.PathPrefix() != norm.PathPrefix() {
			return Record{}, ErrKeyRequired
		}
	}
	before := s.DeepCopy()
	if s.Data == nil {
		s.Data = map[string][]byte{}
	}
	s.Data[KeyEndpoint] = raw
	if key != nil {
		s.Data[KeyAPIKey] = key
	} else if ValidKey(s.Data[KeyAPIKey]) != nil {
		return Record{}, errors.New("this API provider has no usable key; send one")
	}
	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}
	for k, v := range annotations {
		s.Annotations[k] = v
	}
	if err := st.Client.Patch(ctx, &s, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return Record{}, errors.New("API provider could not be saved; retry")
	}
	return record(id, norm, s.Data[KeyAPIKey], &s), nil
}

// Delete removes endpoint id. Projects that opted in lose it on their next
// reconciliation: the proxy key and host are withdrawn and the proxy restarts.
func (st Store) Delete(ctx context.Context, id string) error {
	if err := ValidID(id); err != nil {
		return err
	}
	var s corev1.Secret
	err := st.Client.Get(ctx, types.NamespacedName{Namespace: st.Namespace, Name: SecretName(id)}, &s)
	if apierrors.IsNotFound(err) {
		return ErrNotFound
	}
	if err != nil {
		return errors.New("API provider unavailable")
	}
	if s.Labels[Label] != id {
		return ErrNotFound
	}
	if err := st.Client.Delete(ctx, &s, client.Preconditions{UID: &s.UID}); err != nil && !apierrors.IsNotFound(err) {
		return errors.New("API provider could not be deleted")
	}
	return nil
}
