package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/telemetry"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/auditlog"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/forgejo"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/notify"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/registration"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// dist is the OpenUI console built from web/ (npm run build).
//
//go:embed dist
var dist embed.FS

//go:embed style.css
var style []byte

//go:embed shell.js
var shell []byte

//go:embed console.css
var consoleStyle []byte

type Server struct {
	Client                             client.Client
	Host                               forgejo.Host
	Namespace, Owner, Password, Origin string
	OIDC                               *OIDC
	AllowBasic                         bool
	T3Connect                          bool
	GitHost, GitOrigin                 string
	GitHubOwner                        string
	SandboxControl                     *SandboxControl
	RunRecords                         *RunRecords
	Handoffs                           *Handoffs
	LAN                                *LANGrants
	// Downloads enables "Download into sandbox" for project sandboxes.
	Downloads *Downloads
	// Providers enables brokered provider opt-in (providers.go).
	Providers *Providers
	// ProviderLogins enables signing a provider in from the console
	// (provider_logins.go).
	ProviderLogins *ProviderLogins
	// GitHubBrokering enables per-project GitHub opt-in (github_access.go).
	GitHubBrokering bool
	// Reference is the deployment's reference rules, shown read only next to
	// every project's own rules (README "Reference rules").
	Reference Reference
	// History reads each project's access history. Nil reads Audit.
	History HistoryStore
	// Audit records console actions in each project's history: PostgreSQL
	// when configured, else audit ConfigMaps in Namespace.
	Audit *auditlog.Log
	// Database serves access requests, exact approvals and proxy summaries
	// (D13). Nil refuses those endpoints with an explanation.
	Database *Database
	// OrcaPairing mints spoke desktop pairing offers when hubspoke public
	// domain is configured. Nil or empty Domain hides the endpoint.
	OrcaPairing *OrcaPairing
	// AOPairing mints Agent Orchestrator pairing codes; nil disables it.
	AOPairing *AOPairing
	// Hub mints phone pairing offers and lists/revokes hub devices when the
	// private hub-admin mTLS endpoint is configured. Nil hides the page.
	Hub *Hub
	// Notifier pings the operator's phone when a request enters pending
	// (docs/notifications.md). Nil sends nothing.
	Notifier *notify.Notifier
}

// Reference is the reference list as the console shows it.
type Reference struct {
	Digest string          `json:"digest"`
	Rules  []api.HTTPSRule `json:"rules"`
}

// openUISpinnerStyle allows the one stylesheet OpenUI's Renderer injects on mount
// (its query-loader keyframes). web/src/factory/csp.test.ts checks the hash still
// matches the installed @openuidev/react-lang.
const openUISpinnerStyle = "'sha256-vai9tBS1dbqDlLt2vYYQwJl16j1hMfOCO5KhCK8LRBg='"

type actorKey struct{}

// approverKey holds the approver group of an OIDC session ("" otherwise).
type approverKey struct{}

func equal(a, b string) bool {
	aHash := sha256.Sum256([]byte(a))
	bHash := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(aHash[:], bHash[:]) == 1
}
func (s *Server) Handler() (http.Handler, error) {
	u, e := url.Parse(s.Origin)
	if e != nil || u.Host == "" || (u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || s.Password != "" && len(s.Password) < 32 || s.AllowBasic && len(s.Password) < 32 || s.OIDC == nil && !s.AllowBasic {
		return nil, errors.New("dashboard requires an explicit HTTPS origin and OIDC or explicitly enabled static authentication")
	}
	if s.SandboxControl != nil {
		if e := s.SandboxControl.Validate(); e != nil {
			return nil, e
		}
	}
	if s.RunRecords != nil {
		if e := s.RunRecords.Validate(); e != nil {
			return nil, e
		}
	}
	if s.Downloads != nil {
		if e := s.Downloads.Validate(); e != nil {
			return nil, e
		}
	}
	mux := http.NewServeMux()
	index, e := dist.ReadFile("dist/index.html")
	if e != nil {
		return nil, errors.New("console build is missing; run npm run build in web/")
	}
	assets, _ := fs.Sub(dist, "dist")
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(index)
	})
	mux.Handle("GET /assets/", http.FileServerFS(assets))
	mux.HandleFunc("GET /style.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Write(style)
	})
	mux.HandleFunc("GET /shell.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Write(shell)
	})
	mux.HandleFunc("GET /console.css", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Write(consoleStyle)
	})
	mux.HandleFunc("GET /api/v1/repositories", func(w http.ResponseWriter, r *http.Request) {
		repos, e := s.Host.Discover(r.Context())
		if e != nil {
			http.Error(w, "repository discovery unavailable", 502)
			return
		}
		writeJSON(w, repos)
	})
	mux.HandleFunc("GET /api/v1/orchestrator-classes", s.listOrchestratorClasses)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/orca-pairing", s.mintOrcaPairing)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/ao-pairing", s.mintAOPairing)
	mux.HandleFunc("POST /api/v1/hub/pairing", s.mintHubPairing)
	mux.HandleFunc("GET /api/v1/hub/devices", s.listHubDevices)
	mux.HandleFunc("DELETE /api/v1/hub/devices/{id}", s.revokeHubDevice)
	mux.HandleFunc("GET /api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		actor, _ := r.Context().Value(actorKey{}).(string)
		session := map[string]any{"actor": actor, "oidc": s.OIDC != nil, "sandboxControl": s.SandboxControl != nil, "t3Connect": s.T3Connect, "githubOwner": s.GitHubOwner, "runRecords": s.RunRecords != nil, "orcaSpokePairing": s.orcaPairingEnabled(), "aoPairing": s.aoPairingEnabled(), "hubPairing": s.hubEnabled()}
		if s.LAN != nil {
			session["lanHosts"] = true
			session["lanAllowed"] = s.LAN.Config.AllowedStrings()
		}
		if s.Providers != nil {
			session["providers"] = []string{"grok", "cursor", "codex", "claude"}
		}
		session["providerLogins"] = s.ProviderLogins != nil
		db := s.Database.status()
		session["database"] = map[string]any{"configured": db.Configured, "ready": db.Ready, "reason": db.Reason}
		approver, _ := r.Context().Value(approverKey{}).(string)
		session["approver"] = approver != ""
		if s.Downloads != nil {
			session["downloads"] = true
			session["downloadMaxBytes"] = s.Downloads.MaxBytes
			session["uploads"] = true
			session["uploadChunkBytes"] = UploadChunkBytes
		}
		for k, v := range s.Handoffs.session() {
			session[k] = v
		}
		writeJSON(w, session)
	})
	if s.RunRecords != nil {
		mux.HandleFunc("GET /api/v1/runs", s.RunRecords.list)
		mux.HandleFunc("GET /api/v1/runs/{id}", s.RunRecords.get)
	}
	if s.Handoffs != nil {
		if e := s.Handoffs.Validate(); e != nil {
			return nil, e
		}
		mux.HandleFunc("POST /api/v1/handoffs", s.Handoffs.create)
		mux.HandleFunc("GET /api/v1/handoffs", s.Handoffs.list)
		mux.HandleFunc("GET /api/v1/handoffs/{name}", s.Handoffs.get)
		mux.HandleFunc("POST /api/v1/orca-projects", s.Handoffs.publishProject)
		mux.HandleFunc("GET /api/v1/orca-projects", s.Handoffs.listProjects)
		mux.HandleFunc("GET /api/v1/orca-projects/{name}", s.Handoffs.getProject)
	}
	mux.HandleFunc("GET /api/v1/workspaces", func(w http.ResponseWriter, r *http.Request) {
		list := &api.ProjectWorkspaceList{}
		if e := s.Client.List(r.Context(), list, client.InNamespace(s.Namespace)); e != nil {
			http.Error(w, "workspace catalog unavailable", 503)
			return
		}
		writeJSON(w, list.Items)
	})
	mux.HandleFunc("POST /api/v1/workspaces", s.create)
	mux.HandleFunc("PATCH /api/v1/workspaces/{name}", s.change)
	mux.HandleFunc("PATCH /api/v1/workspaces/{name}/access", s.changeAccess)
	mux.HandleFunc("GET /api/v1/access-profiles", s.accessProfiles)
	mux.HandleFunc("PATCH /api/v1/workspaces/{name}/access-level", s.changeLevel)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/lock", s.lockNow)
	mux.HandleFunc("GET /api/v1/workspaces/{name}/grants", s.listGrants)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/grants", s.addGrant)
	mux.HandleFunc("DELETE /api/v1/workspaces/{name}/grants/{grant}", s.removeGrant)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/repositories", s.enrollRepository)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/lan-hosts", s.addLANHost)
	mux.HandleFunc("DELETE /api/v1/workspaces/{name}/lan-hosts/{address}", s.removeLANHost)
	mux.HandleFunc("GET /api/v1/provider-leases", s.providerLeases)
	mux.HandleFunc("GET /api/v1/provider-logins", s.providerLoginsStatus)
	mux.HandleFunc("POST /api/v1/provider-logins/{provider}", s.startProviderLogin)
	mux.HandleFunc("DELETE /api/v1/provider-logins/{provider}", s.cancelProviderLogin)
	mux.HandleFunc("GET /api/v1/reference-rules", func(w http.ResponseWriter, r *http.Request) {
		out := s.Reference
		if out.Rules == nil {
			out.Rules = []api.HTTPSRule{}
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("GET /api/v1/api-providers", s.listAPIProviders)
	mux.HandleFunc("PUT /api/v1/api-providers/{id}", s.putAPIProvider)
	mux.HandleFunc("DELETE /api/v1/api-providers/{id}", s.deleteAPIProvider)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/providers", s.addProvider)
	mux.HandleFunc("DELETE /api/v1/workspaces/{name}/providers/{provider}", s.removeProvider)
	mux.HandleFunc("PUT /api/v1/workspaces/{name}/github", s.setGitHub)
	mux.HandleFunc("DELETE /api/v1/workspaces/{name}/github", s.removeGitHub)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/github/approvals", s.approveGitHub)
	mux.HandleFunc("GET /api/v1/workspaces/{name}/audit", s.audit)
	mux.HandleFunc("GET /api/v1/database", s.databaseStatus)
	mux.HandleFunc("GET /api/v1/workspaces/{name}/access-requests", s.listRequests)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/access-requests", s.createRequest)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/access-requests/{id}/decision", s.decide)
	mux.HandleFunc("GET /api/v1/workspaces/{name}/approvals", s.listApprovals)
	mux.HandleFunc("DELETE /api/v1/workspaces/{name}/approvals/{id}", s.revokeApproval)
	mux.HandleFunc("GET /api/v1/workspaces/{name}/egress-rules", s.listEgressRules)
	mux.HandleFunc("POST /api/v1/workspaces/{name}/egress-rules", s.addEgressRule)
	mux.HandleFunc("DELETE /api/v1/workspaces/{name}/egress-rules/{id}", s.revokeEgressRule)
	mux.HandleFunc("GET /api/v1/workspaces/{name}/proxy-requests", s.listProxyRequests)
	mux.HandleFunc("GET /api/v1/workspaces/{name}/clients", s.clients)
	if s.Downloads != nil {
		mux.HandleFunc("POST /api/v1/workspaces/{name}/download-checks", s.startDownloadCheck)
		mux.HandleFunc("GET /api/v1/workspaces/{name}/download-checks/{id}", s.getDownloadCheck)
		mux.HandleFunc("POST /api/v1/workspaces/{name}/downloads", s.startDownload)
		mux.HandleFunc("GET /api/v1/workspaces/{name}/downloads", s.listDownloads)
		mux.HandleFunc("GET /api/v1/workspaces/{name}/downloads/{id}", s.getDownload)
		mux.HandleFunc("POST /api/v1/workspaces/{name}/downloads/{id}/cancel", s.cancelDownload)
		mux.HandleFunc("POST /api/v1/workspaces/{name}/uploads", s.startUpload)
		mux.HandleFunc("GET /api/v1/workspaces/{name}/uploads", s.listUploads)
		mux.HandleFunc("GET /api/v1/workspaces/{name}/uploads/{id}", s.getUpload)
		mux.HandleFunc("PUT /api/v1/workspaces/{name}/uploads/{id}/data", s.uploadData)
		mux.HandleFunc("POST /api/v1/workspaces/{name}/uploads/{id}/cancel", s.cancelUpload)
	}
	if s.SandboxControl != nil {
		mux.Handle("/sandboxes/", s.SandboxControl.Handler(s.Origin))
		mux.HandleFunc("GET /sandboxes", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/sandboxes/", http.StatusSeeOther) })
	}
	if s.OIDC != nil {
		mux.HandleFunc("POST /auth/logout", s.OIDC.Logout)
	}
	// Route patterns come from the mux itself: a fixed set, never raw paths.
	route := func(r *http.Request) string { _, pattern := mux.Handler(r); return pattern }
	return telemetry.HTTP("console", route, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// img-src data: lets the Hub page show the pairing QR, a PNG data URL
		// (hubadmin.ValidateOffer accepts nothing else).
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' "+openUISpinnerStyle+"; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if s.OIDC != nil && r.Method == "GET" {
			if r.URL.Path == "/auth/signed-out" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				io.WriteString(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Signed out</title><link rel="stylesheet" href="/style.css"><main class="plain"><h1>You are signed out</h1><p>Your dashboard session has ended. Your identity provider may still have a login session.</p><p><a class="button primary" href="/auth/login">Sign in again</a></p></main></html>`)
				return
			}
			if r.URL.Path == "/style.css" {
				mux.ServeHTTP(w, r)
				return
			}
			if r.URL.Path == "/auth/login" {
				s.OIDC.Login(w, r)
				return
			}
			if r.URL.Path == "/auth/callback" {
				s.OIDC.Callback(w, r)
				return
			}
		}
		bearer := s.Password != "" && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") && equal(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), s.Password)
		user, pass, basic := r.BasicAuth()
		basic = s.AllowBasic && s.Password != "" && basic && user == "operator" && equal(pass, s.Password)
		subject := ""
		session := false
		if s.OIDC != nil {
			subject, session = s.OIDC.Subject(r)
		}
		if !bearer && !basic && !session {
			if s.OIDC != nil && r.Method == "GET" && (r.URL.Path == "/" || strings.HasPrefix(r.URL.Path, "/sandboxes")) {
				http.Redirect(w, r, "/auth/login", 302)
				return
			}
			if s.AllowBasic {
				w.Header().Set("WWW-Authenticate", `Basic realm="Project workspaces", charset="UTF-8"`)
			}
			http.Error(w, "authentication required; sign in at /auth/login", 401)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			origin := r.Header.Get("Origin")
			if origin != "" && origin != s.Origin || (basic || session) && origin != s.Origin {
				http.Error(w, "same-origin request required", 403)
				return
			}
			// Upload parts are raw bytes. They stay out of reach of cross-site
			// forms: application/octet-stream and X-Upload-Offset both force a
			// CORS preflight, and the Origin check above already applies.
			uploadPart := s.Downloads != nil && r.Method == "PUT" && uploadDataPath.MatchString(r.URL.Path) &&
				r.Header.Get("Content-Type") == "application/octet-stream" && r.Header.Get("X-Upload-Offset") != ""
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") && !uploadPart && !(s.SandboxControl != nil && strings.HasPrefix(r.URL.Path, "/sandboxes/") && r.Method == "POST") {
				http.Error(w, "JSON required", 415)
				return
			}
		}
		method := "oidc"
		if bearer {
			subject = "automation-token"
			method = "bearer"
		} else if basic {
			subject = "static-operator"
			method = "basic"
		}
		timeout := 25 * time.Second
		if s.Downloads != nil && (r.Method == "PUT" && uploadDataPath.MatchString(r.URL.Path) || s.SandboxControl != nil && r.Method == "POST" && r.URL.Path == "/sandboxes/upload-data") {
			// One upload part may take longer than the console's usual request
			// bounds on a slow link; it gets its own, still bounded, deadlines.
			timeout = chunkDeadline + uploadFinishWait
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now().Add(chunkDeadline))
			_ = rc.SetWriteDeadline(time.Now().Add(timeout + 30*time.Second))
		}
		approver := ""
		if method == "oidc" && s.OIDC != nil {
			// Only an OIDC sign-in carries group membership: the automation
			// token and static login never approve (D13).
			approver = s.OIDC.ApproverGroup(r)
		}
		ctx, cancel := context.WithTimeout(context.WithValue(context.WithValue(context.WithValue(r.Context(), actorKey{}, subject), authKey{}, method), approverKey{}, approver), timeout)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})), nil
}
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return e
	}
	var extra any
	if e := d.Decode(&extra); e != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

var errNameInUse = errors.New("project name already exists")

// releaseRemovedName deletes a workspace only after removal has been verified,
// so the same project name can be requested again.
func (s *Server) releaseRemovedName(ctx context.Context, name string) error {
	existing := &api.ProjectWorkspace{}
	if e := s.Client.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: name}, existing); e != nil {
		if apierrors.IsNotFound(e) {
			return nil
		}
		return e
	}
	if existing.Spec.DesiredState != api.DesiredRemoved || existing.Status.Phase != api.PhaseRemoved || !existing.DeletionTimestamp.IsZero() {
		return errNameInUse
	}
	original := append([]string(nil), existing.Finalizers...)
	kept := make([]string, 0, len(original))
	for _, f := range original {
		if f != api.Finalizer {
			kept = append(kept, f)
		}
	}
	existing.Finalizers = kept
	if e := s.Client.Update(ctx, existing); e != nil {
		return e
	}
	if e := s.Client.Delete(ctx, existing); e != nil && !apierrors.IsNotFound(e) {
		return e
	}
	return nil
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Name       string          `json:"name"`
		Repository string          `json:"repository"`
		HTTPS      []api.HTTPSRule `json:"https,omitempty"`
		Registries []string        `json:"registries,omitempty"`
		// AccessProfile names the cell's AccessProfile; empty takes the cluster default.
		AccessProfile string `json:"accessProfile,omitempty"`
		// OrchestratorClassName names the agent client (such as orca). It is
		// fixed at creation; empty means the deployment default.
		OrchestratorClassName string `json:"orchestratorClassName,omitempty"`
	}
	if e := decode(w, r, &request); e != nil || !validName.MatchString(request.Name) || forgejo.ValidateRepository(request.Repository, s.Owner) != nil {
		http.Error(w, "invalid project name or repository", 400)
		return
	}
	profile := request.AccessProfile
	if profile == "" {
		name, e := s.defaultProfile(r.Context())
		if e != nil {
			http.Error(w, "access profiles unavailable", 503)
			return
		}
		profile = name
	} else if _, code, e := s.projectProfile(r.Context(), profile); e != nil {
		http.Error(w, e.Error(), code)
		return
	}
	rules, e := s.accessRules(request.Repository, request.Registries, request.HTTPS)
	if e != nil {
		http.Error(w, "invalid HTTPS policy: "+e.Error(), 400)
		return
	}
	if request.OrchestratorClassName != "" {
		ok, e := s.orchestratorAvailable(r.Context(), request.OrchestratorClassName)
		if e != nil {
			http.Error(w, "orchestrator classes unavailable", 503)
			return
		}
		if !ok {
			http.Error(w, "agent client "+strconv.Quote(request.OrchestratorClassName)+" is not available on this installation", 400)
			return
		}
	}
	actor, _ := r.Context().Value(actorKey{}).(string)
	if e := s.releaseRemovedName(r.Context(), request.Name); e != nil {
		if errors.Is(e, errNameInUse) {
			http.Error(w, "project name already exists", 409)
		} else {
			http.Error(w, "project request could not be saved", 503)
		}
		return
	}
	obj := &api.ProjectWorkspace{TypeMeta: metav1.TypeMeta{APIVersion: api.GroupVersion.String(), Kind: "ProjectWorkspace"}, ObjectMeta: metav1.ObjectMeta{Name: request.Name, Namespace: s.Namespace, Annotations: map[string]string{"projects.agentwork.dev/requested-by": actor}}, Spec: api.WorkspaceSpec{Repository: request.Repository, DesiredState: api.DesiredRunning, HTTPS: rules, AccessProfileName: profile, OrchestratorClassName: request.OrchestratorClassName}}
	if e := s.Client.Create(r.Context(), obj); e != nil {
		if apierrors.IsAlreadyExists(e) {
			http.Error(w, "project name already exists", 409)
		} else {
			http.Error(w, "project request could not be saved", 503)
		}
		return
	}
	w.WriteHeader(201)
	writeJSON(w, obj)
}
func (s *Server) change(w http.ResponseWriter, r *http.Request) {
	var request struct {
		DesiredState    api.DesiredState `json:"desiredState"`
		ResourceVersion string           `json:"resourceVersion"`
	}
	if e := decode(w, r, &request); e != nil || request.ResourceVersion == "" || !request.DesiredState.Valid() {
		http.Error(w, "state and resourceVersion required", 400)
		return
	}
	actor, _ := r.Context().Value(actorKey{}).(string)
	name := r.PathValue("name")
	// Do not require the client's resourceVersion to match. Status updates bump
	// it constantly, so Pause otherwise fails with a stale poll. Re-get and
	// retry conflicts while applying only DesiredState.
	for attempt := 0; attempt < 5; attempt++ {
		obj := &api.ProjectWorkspace{}
		if e := s.Client.Get(r.Context(), types.NamespacedName{Namespace: s.Namespace, Name: name}, obj); e != nil {
			http.Error(w, "project unavailable", 404)
			return
		}
		if !obj.DeletionTimestamp.IsZero() || !obj.Spec.DesiredState.CanMoveTo(request.DesiredState) {
			http.Error(w, "removed projects cannot be reopened; create a new project", 409)
			return
		}
		if request.DesiredState == api.DesiredRunning && obj.Spec.DesiredState == api.DesiredPaused && obj.UID != "" {
			if !obj.Settled(api.PhasePaused) || !s.accessApplied(r, obj) {
				http.Error(w, "wait for the paused project and access update to reconcile before resuming", 409)
				return
			}
		}
		if obj.Spec.DesiredState == request.DesiredState {
			writeJSON(w, obj)
			return
		}
		if obj.Annotations == nil {
			obj.Annotations = map[string]string{}
		}
		obj.Annotations["projects.agentwork.dev/requested-by"] = actor
		obj.Spec.DesiredState = request.DesiredState
		if e := s.Client.Update(r.Context(), obj); e != nil {
			if apierrors.IsConflict(e) && attempt < 4 {
				continue
			}
			http.Error(w, "project update failed; refresh before retrying", 409)
			return
		}
		writeJSON(w, obj)
		return
	}
}
func (s *Server) clients(w http.ResponseWriter, r *http.Request) {
	obj := &api.ProjectWorkspace{}
	if e := s.Client.Get(r.Context(), types.NamespacedName{Namespace: s.Namespace, Name: r.PathValue("name")}, obj); e != nil {
		http.Error(w, "project unavailable", 404)
		return
	}
	cm := &corev1.ConfigMap{}
	name := registration.ConfigMapName(string(obj.UID))
	err := s.Client.Get(r.Context(), types.NamespacedName{Namespace: s.Namespace, Name: name}, cm)
	if apierrors.IsNotFound(err) {
		writeJSON(w, map[string]any{"clients": []any{}, "owners": map[string]string{}})
		return
	}
	if err != nil {
		http.Error(w, "client ledger unavailable", 503)
		return
	}
	if cm.Labels[api.OwnerLabel] != string(obj.UID) {
		http.Error(w, "client ledger ownership mismatch", 409)
		return
	}
	ledger, err := registration.DecodeConfigMapData(cm.Data)
	if err != nil {
		http.Error(w, "client ledger unavailable", 503)
		return
	}
	clients := []map[string]string{}
	for kind, rec := range ledger.Clients {
		clients = append(clients, map[string]string{"kind": kind, "state": string(rec.State), "id": rec.ID, "path": rec.Path})
	}
	writeJSON(w, map[string]any{"clients": clients, "owners": ledger.Owners})
}
