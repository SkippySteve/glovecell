package controller

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	ao "git.cluster.aimingupward.com/steve/agent-project-controller/internal/agentorchestrator"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/auditlog"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/forge"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/forgejo"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/network"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/orchestrator"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/sessionhub"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

var sandboxGVK = schema.GroupVersionKind{Group: "agents.x-k8s.io", Version: "v1beta1", Kind: "Sandbox"}

type Config struct {
	Namespace, GitHost, ForgejoOrigin, Owner, Image, RuntimeClass, StorageClass string
	RegistrarNamespace                                                          string
	GitHubOwner                                                                 string
	ProxyImage                                                                  string
	ProxyRuntimeGuard                                                           bool
	BootstrapImageSource                                                        string
	StorageSize                                                                 string
	WorkerResources, ProxyResources                                             ResourceProfile
	WorkerScheduling, ProxyScheduling                                           Scheduling

	// WorkerExecClusterRole, when set, is bound to the controller's own
	// ServiceAccount (ControllerServiceAccount in Namespace) in each project
	// namespace, so pods/exec never needs a cluster-wide grant.
	WorkerExecClusterRole, ControllerServiceAccount string

	// ProjectAccessClusterRole, when set, is bound to the controller's own
	// ServiceAccount in each project namespace, so project Secrets and
	// deleting the project namespace never need a cluster-wide grant.
	ProjectAccessClusterRole string

	// ReferenceRules are the deployment's read-only reference rules
	// (proxy.ReferenceRules, README "Reference rules"), added to every
	// project's proxy policy after its own rules. ReferenceDigest names the
	// list in audit records.
	ReferenceRules  []api.HTTPSRule
	ReferenceDigest string

	// VendorTelemetry allows the fixed vendor collection routes in the proxy.
	VendorTelemetry bool

	// OrcaHubSpoke runs orcad in project workers and waits for the hub
	// (`agent-project-controller hubspoke --watch`) to enroll them. Requires
	// OrcaRuntimeImage (orca-pilot or equivalent) and HUBSPOKE_ORCA_ENABLED on
	// the controller. Off by default.
	OrcaHubSpoke bool
	// OrcaRuntimeImage is the digest-pinned image that contains orcad. Empty
	// keeps today's sleep worker even when OrcaHubSpoke is set.
	OrcaRuntimeImage string
	// OrcaOrchestratorClass is the OrchestratorClass name that selects the
	// hub-spoke path (default "orca").
	OrcaOrchestratorClass string
	// OrcaSpokePublicDomain is the DNS suffix for desktop-reachable spoke
	// hosts (<project>.<domain>). Empty keeps cluster-local pairing only
	// (phone via hub still works; desktop outside the cluster cannot dial).
	// Independent of PUBLIC_ORIGIN and hubspoke.hub.publicAddress.
	OrcaSpokePublicDomain string
	// OrcaSpokeGateway* select the Gateway API listener for spoke HTTPRoutes.
	OrcaSpokeGatewayName      string
	OrcaSpokeGatewayNamespace string
	OrcaSpokeGatewaySection   string
	// OrcaHubNamespace is the hub's pod namespace (Traefik CNP peer + docs).
	OrcaHubNamespace string
	// HubLogsClusterRole, when set with OrcaHubSpoke, is bound to the hub's
	// ServiceAccount (HubServiceAccount in OrcaHubNamespace) in each project
	// namespace, so the hub reads worker logs only in cells instead of
	// through a cluster-wide grant. Empty leaves project RBAC unchanged.
	HubLogsClusterRole string
	// HubServiceAccount is the hub's ServiceAccount name (default orca-hub).
	HubServiceAccount string

	// ClusterRead is the opt-in per-cell cluster read (cluster_read.go). Nil:
	// off.
	ClusterRead *ClusterReadConfig

	// HerdrCoreEnabled starts herdr-core (`hc server`) in workers whose
	// OrchestratorClassName matches HerdrOrchestratorClass (docs/herdr.md).
	// Off by default; requires the workspace image that ships hc.
	HerdrCoreEnabled bool
	// HerdrOrchestratorClass is the OrchestratorClass name that selects the
	// herdr-core worker path (default "herdr").
	HerdrOrchestratorClass string
	// GloveHubExecClusterRole, when set with HerdrCoreEnabled, is bound to
	// glove-hub's ServiceAccount (GloveHubServiceAccount in GloveHubNamespace)
	// in the namespace of each workspace that uses HerdrOrchestratorClass, and
	// removed when it stops using it: the in-cluster Herdr hub can exec into
	// Herdr cells and nothing else (glove_hub_access.go).
	GloveHubExecClusterRole string
	GloveHubNamespace       string
	GloveHubServiceAccount  string

	// AgentOrchestratorEnabled runs the Agent Orchestrator daemon in workers
	// whose OrchestratorClassName matches AgentOrchestratorClass (default
	// "ao"), from AgentOrchestratorImage (digest-pinned, Dockerfile target
	// ao-workspace). Off by default (docs/agent-orchestrator.md).
	AgentOrchestratorEnabled bool
	AgentOrchestratorImage   string
	AgentOrchestratorClass   string
	// AgentOrchestratorDomain is the DNS suffix of device-facing cell hosts
	// (<workspace>.<domain>). Empty publishes nothing: the daemon runs but
	// no device can reach it. The Gateway listener must be LAN/VPN only.
	AgentOrchestratorDomain           string
	AgentOrchestratorGatewayName      string
	AgentOrchestratorGatewayNamespace string
	AgentOrchestratorGatewaySection   string
	// Platform floors (APC #106). Empty is inert; copied into every proxy
	// policy so approvals and project rules cannot override them.
	PlatformFloors proxy.PlatformFloors
	// AuditAssignmentFeed publishes per-cell host audit assignments into
	// ConfigMap AuditAssignmentFeedConfigMap in Namespace (default
	// glovecell-audit-assignments). Off by default; enabling it is the
	// controller half of the inert host feed in the deployment repo (#217).
	AuditAssignmentFeed bool
	// AuditAssignmentFeedConfigMap overrides the ConfigMap name. Empty uses
	// glovecell-audit-assignments.
	AuditAssignmentFeedConfigMap string

	// CellTokens lists brokered providers whose workers receive a per-cell
	// stand-in instead of the real access token (PROVIDER_CELL_TOKENS,
	// cell_tokens.go). Turn on only once every cell's proxy runs an image that
	// understands cellToken: an older proxy refuses the field (fails closed).
	CellTokens map[string]bool

	// SessionHubEnabled lets workspaces opt into the shared session hub
	// (spec.sessionHub.enabled, session_hub.go). Off by default. Needs
	// SessionHubImage and at least one allowlisted agent.
	SessionHubEnabled bool
	SessionHubImage   string
	SessionHubAgents  []sessionhub.Agent
	// SessionHubLauncherImage overrides the launcher's image (default: Image,
	// Glovecell's workspace image). A deployment uses it for its own image
	// built on the workspace image, for example with Claude Code added.
	SessionHubLauncherImage string
}

func (c Config) Validate() error {
	switch c.GitHost {
	case "", "forgejo", "github":
	default:
		return errors.New("git host must be forgejo or github")
	}
	if c.Namespace == "" || c.Owner == "" || c.RuntimeClass == "" || c.StorageClass == "" {
		return errors.New("control namespace, repository owner, runtime class and storage class required")
	}
	if err := validateRegistrarNamespace(c.RegistrarNamespace, c.Namespace); err != nil {
		return err
	}
	if err := validateWorkerExec(c.WorkerExecClusterRole, c.ControllerServiceAccount); err != nil {
		return err
	}
	if err := validateProjectAccess(c.ProjectAccessClusterRole, c.ControllerServiceAccount); err != nil {
		return err
	}
	if err := validateHubLogs(c.HubLogsClusterRole, c.HubServiceAccount, c.OrcaHubSpoke); err != nil {
		return err
	}
	if err := validateClusterRead(c.ClusterRead); err != nil {
		return err
	}
	if err := validateGloveHub(c.GloveHubExecClusterRole, c.GloveHubNamespace, c.GloveHubServiceAccount, c.HerdrCoreEnabled); err != nil {
		return err
	}
	if err := c.validateAgentOrchestrator(); err != nil {
		return err
	}
	if err := validateSessionHub(c.SessionHubEnabled, c.SessionHubImage, c.SessionHubAgents); err != nil {
		return err
	}
	if q, e := resource.ParseQuantity(c.StorageSize); e != nil || q.Sign() <= 0 {
		return errors.New("invalid storage size")
	}
	for _, placement := range []Scheduling{c.WorkerScheduling, c.ProxyScheduling} {
		if err := placement.Validate(); err != nil {
			return err
		}
	}
	if _, _, e := c.resources(); e != nil {
		return e
	}
	if c.BootstrapImageSource != "" && c.BootstrapImageSource != "workspace" && c.BootstrapImageSource != "proxy" {
		return errors.New("BOOTSTRAP_IMAGE_SOURCE must be workspace or proxy")
	}
	for _, image := range []string{c.Image, c.proxyImage()} {
		digest := strings.Split(image, "@sha256:")
		if len(digest) != 2 || digest[0] == "" || len(digest[1]) != 64 {
			return errors.New("workspace image requires a sha256 digest")
		}
		if _, e := hex.DecodeString(digest[1]); e != nil {
			return errors.New("invalid image digest")
		}
	}
	if c.OrcaHubSpoke {
		digest := strings.Split(c.OrcaRuntimeImage, "@sha256:")
		if len(digest) != 2 || digest[0] == "" || len(digest[1]) != 64 {
			return errors.New("ORCA_RUNTIME_IMAGE requires a sha256 digest when hubspoke is enabled")
		}
		if _, e := hex.DecodeString(digest[1]); e != nil {
			return errors.New("invalid ORCA_RUNTIME_IMAGE digest")
		}
		domain := strings.TrimSpace(c.OrcaSpokePublicDomain)
		if domain != "" {
			if strings.Contains(domain, "/") || strings.Contains(domain, ":") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
				return errors.New("HUBSPOKE_SPOKE_DOMAIN must be a DNS suffix without scheme or port")
			}
			if strings.TrimSpace(c.OrcaSpokeGatewayName) == "" || strings.TrimSpace(c.OrcaSpokeGatewayNamespace) == "" || strings.TrimSpace(c.OrcaSpokeGatewaySection) == "" {
				return errors.New("HUBSPOKE_SPOKE_GATEWAY_NAME/NAMESPACE/SECTION required when HUBSPOKE_SPOKE_DOMAIN is set")
			}
		}
	}
	return nil
}
func (c Config) bootstrapImage() string {
	if c.BootstrapImageSource == "proxy" {
		return c.proxyImage()
	}
	return c.Image
}

func (c Config) proxyImage() string {
	if c.ProxyImage != "" {
		return c.ProxyImage
	}
	return c.Image
}

// ProjectAccess owns externally registered application access for a sandbox.
// Orchestrator adapters (internal/orchestrator) implement it.
type ProjectAccess = orchestrator.Access

type Reconciler struct {
	IndependentCodexWorkspaceUID string
	ReaderWorkspaceUID           string
	ReaderRoute                  *proxy.ReaderRoute
	// Access is the deployment's default orchestrator, used by workspaces
	// without spec.orchestratorClassName: T3 Connect when enabled, else nil.
	Access ProjectAccess
	// Orchestrators holds the adapters OrchestratorClasses may name. A
	// workspace naming a class this registry cannot serve is refused.
	Orchestrators *orchestrator.Registry
	client.Client
	Host    forge.Forge
	Network network.Provider
	Config  Config
	// LAN is the operator's home-LAN grant setting; empty disables grants.
	LAN                     network.LANConfig
	GitHubToken             string
	MuseSubscriptionKeyFile string
	// ProviderLeases is the trusted Secret the provider broker writes; nil
	// turns spec.providers off (see providers.go).
	ProviderLeases *types.NamespacedName
	// Events publishes lifecycle Events (events.k8s.io/v1) regarding each
	// workspace (events.go). Nil publishes nothing.
	Events events.EventRecorder
	// AuditLog keeps the durable history (D13: PostgreSQL). Nil writes the
	// audit ConfigMaps in Config.Namespace, as before.
	AuditLog *auditlog.Log
	// Forges resolves spec.forgeClassName (forge_class.go). Nil allows only
	// the configured forge (Host and Config).
	Forges *forge.Resolver
	// GitHubLease is the trusted Secret the GitHub broker writes; nil turns
	// spec.github off (see github.go).
	GitHubLease *types.NamespacedName
	// Approvals is the database Ask mode reads (approvals.go); nil keeps Ask
	// mode off for every cell. ApprovalChanges wakes the controller for a
	// cell when a person decides, revokes or adds a rule; nil relies on the
	// periodic reconcile.
	Approvals       ApprovalSource
	ApprovalChanges *ApprovalNotifier
}

var duration, _ = otel.Meter("agent-project-controller").Float64Histogram("workspace.reconcile.duration", metric.WithUnit("s"))
var attempts, _ = otel.Meter("agent-project-controller").Int64Counter("workspace.reconcile.attempts")

func (r *Reconciler) Setup(m ctrl.Manager) error {
	gauge, e := otel.Meter("agent-project-controller").Int64ObservableGauge("workspace.environments")
	if e != nil {
		return e
	}
	_, e = otel.Meter("agent-project-controller").RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		var list api.ProjectWorkspaceList
		if e := r.List(ctx, &list, client.InNamespace(r.Config.Namespace)); e != nil {
			return e
		}
		counts := map[string]int64{}
		for _, w := range list.Items {
			counts[phaseLabel(w.Status.Phase)]++
		}
		for phase, n := range counts {
			o.ObserveInt64(gauge, n, metric.WithAttributes(attribute.String("phase", phase)))
		}
		return nil
	}, gauge)
	if e != nil {
		return e
	}
	// A grant change or expiry, and a profile edit, reconcile the cells concerned.
	grantCell := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		g, ok := o.(*api.AccessGrant)
		if !ok || g.Namespace != r.Config.Namespace || g.Spec.Cell == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: g.Namespace, Name: g.Spec.Cell}}}
	})
	profileCells := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		var list api.ProjectWorkspaceList
		if err := r.List(ctx, &list, client.InNamespace(r.Config.Namespace)); err != nil {
			return nil
		}
		var out []reconcile.Request
		for _, w := range list.Items {
			if w.Spec.AccessProfileName == o.GetName() {
				out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: w.Namespace, Name: w.Name}})
			}
		}
		return out
	})
	b := ctrl.NewControllerManagedBy(m).For(&api.ProjectWorkspace{}).
		Watches(&api.AccessGrant{}, grantCell).
		Watches(&api.AccessProfile{}, profileCells)
	if r.ApprovalChanges != nil {
		b = b.WatchesRawSource(source.Channel(r.ApprovalChanges.events, &handler.EnqueueRequestForObject{}))
	}
	return b.Complete(r)
}
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	started := time.Now()
	ctx, span := otel.Tracer("agent-project-controller").Start(ctx, "workspace.reconcile")
	defer func() {
		outcome := "success"
		if err != nil {
			outcome = "retry"
			span.SetStatus(codes.Error, "reconciliation will retry")
		}
		opts := metric.WithAttributes(attribute.String("status", outcome))
		duration.Record(ctx, time.Since(started).Seconds(), opts)
		attempts.Add(ctx, 1, opts)
		span.End()
	}()
	if req.Namespace != r.Config.Namespace {
		return ctrl.Result{}, nil
	}
	w := &api.ProjectWorkspace{}
	if e := r.Get(ctx, req.NamespacedName, w); e != nil {
		return ctrl.Result{}, client.IgnoreNotFound(e)
	}
	// Every forge operation below uses the workspace's own forge. When its
	// class does not resolve, every forge call fails: nothing is granted, and
	// removal of a workspace that holds a grant waits for revocation.
	r, forgeErr := r.forWorkspace(ctx, w)
	if !w.DeletionTimestamp.IsZero() || w.Spec.DesiredState == api.DesiredRemoved {
		if e := r.remove(ctx, w); e != nil {
			statusErr := r.status(ctx, w, api.PhaseRemoving, false, "CleanupPending", e.Error())
			return ctrl.Result{RequeueAfter: 5 * time.Second}, errors.Join(e, statusErr)
		}
		if w.DeletionTimestamp.IsZero() {
			return ctrl.Result{}, r.status(ctx, w, api.PhaseRemoved, false, "Removed", "Access revoked and owned Kubernetes storage removed")
		}
		controllerutil.RemoveFinalizer(w, api.Finalizer)
		return ctrl.Result{}, r.Update(ctx, w)
	}
	if !controllerutil.ContainsFinalizer(w, api.Finalizer) {
		controllerutil.AddFinalizer(w, api.Finalizer)
		return ctrl.Result{Requeue: true}, r.Update(ctx, w)
	}
	e := forgeErr
	if e == nil {
		e = r.validate(ctx, w)
	}
	if e != nil {
		if stopErr := r.suspend(ctx, w); stopErr != nil {
			return ctrl.Result{}, stopErr
		}
		// A refused policy grants nothing, including LAN hosts.
		if lanErr := r.removeLANPolicy(ctx, w); lanErr != nil {
			return ctrl.Result{}, lanErr
		}
		// Nor brokered provider access.
		if _, providerErr := r.applyProviders(ctx, w, nil, nil); providerErr != nil {
			return ctrl.Result{}, providerErr
		}
		if statusErr := r.status(ctx, w, api.PhaseBlocked, false, classRejection(e), e.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if e := r.ensure(ctx, w); e != nil {
		stopErr := r.suspend(ctx, w)
		statusErr := r.status(ctx, w, api.PhasePreparing, false, "PreparationPending", e.Error())
		return ctrl.Result{RequeueAfter: 5 * time.Second}, errors.Join(e, stopErr, statusErr)
	}
	phase := api.PhasePreparing
	ready := false
	reason := "PreparationPending"
	message := "Waiting for inspected clone and ready Sandbox"
	if w.Spec.DesiredState == api.DesiredPaused {
		phase = api.PhasePausing
		reason = "PausePending"
		message = "Waiting for project processes to terminate"
		gone, e := r.processesGone(ctx, w)
		if e != nil {
			return ctrl.Result{}, e
		}
		if gone {
			phase = api.PhasePaused
			reason = "Paused"
			message = "Project paused; files and repository credentials retained"
		}
	}
	if w.Spec.DesiredState == api.DesiredRunning {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(sandboxGVK)
		if e := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "project"}, u); e != nil {
			return ctrl.Result{}, e
		}
		conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
		for _, raw := range conditions {
			c, _ := raw.(map[string]any)
			if c["type"] == "Ready" && c["status"] == "True" {
				phase = api.PhaseReady
				ready = true
				reason = "ProjectReady"
				message = "Inspected clone completed and project environment is ready"
			}
		}
	}
	if r.Config.ProxyRuntimeGuard && w.Spec.DesiredState == "Running" {
		incident, err := r.proxyHealthIncident(ctx, w)
		if err != nil {
			return ctrl.Result{}, err
		}
		if incident {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, r.status(ctx, w, "Blocked", false, "ProxyQuarantined", "Gateway quarantined; forwarding stopped. Pause the project, correct the source configuration, then replace the proxy pod before resuming. Container restart or restoring a file does not clear quarantine.")
		}
		var deployment appsv1.Deployment
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "proxy"}, &deployment); err != nil {
			return ctrl.Result{}, err
		}
		if deployment.Status.ObservedGeneration < deployment.Generation || deployment.Status.ReadyReplicas != 1 {
			phase, ready, reason, message = "Preparing", false, "ProxyNotReady", "Waiting for healthy gateway policy, credentials and control listener"
		}
	}
	access, e := r.orchestratorAccess(ctx, w)
	if e != nil {
		// The class changed since validation; grant nothing and retry.
		if stopErr := r.suspendOrchestrators(ctx, w, nil, e); stopErr != nil {
			return ctrl.Result{}, stopErr
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, r.status(ctx, w, api.PhaseBlocked, false, classRejection(e), e.Error())
	}
	if access != nil {
		pendingReason, readyMessage := orchestrator.Wording(access)
		if ready {
			if w.Spec.OrchestratorClassName != "" {
				if e := r.audit(ctx, w, orchestratorBound); e != nil {
					return ctrl.Result{}, e
				}
				if r.Access != nil && !sameAccess(r.Access, access) {
					if e := r.Access.Suspend(ctx, w); e != nil {
						return ctrl.Result{RequeueAfter: 5 * time.Second}, e
					}
				}
			}
			if e := access.Ensure(ctx, w); e != nil {
				phase, ready, reason, message = api.PhasePreparing, false, pendingReason, e.Error()
			} else {
				message = readyMessage
			}
		} else if e := r.suspendOrchestrators(ctx, w, access, nil); e != nil {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, e
		}
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, r.status(ctx, w, phase, ready, reason, message)
}
func namespace(w *api.ProjectWorkspace) string {
	return "apc-" + strings.ReplaceAll(string(w.UID), "-", "")
}
func identity(w *api.ProjectWorkspace) string {
	return "apc-" + strings.ReplaceAll(string(w.UID), "-", "")
}
func labels(w *api.ProjectWorkspace) map[string]string {
	return map[string]string{api.OwnerLabel: string(w.UID)}
}
func owner(w *api.ProjectWorkspace, obj client.Object) error {
	if obj.GetLabels()[api.OwnerLabel] != string(w.UID) {
		return errors.New("resource ownership mismatch; refusing adoption or deletion")
	}
	return nil
}
func (r *Reconciler) validate(ctx context.Context, w *api.ProjectWorkspace) error {
	if e := r.Config.Validate(); e != nil {
		return e
	}
	if w.UID == "" {
		return errors.New("workspace UID missing")
	}
	if e := forgejo.ValidateRepository(w.Spec.Repository, r.Config.Owner); e != nil {
		return e
	}
	if e := r.validateRepositories(w); e != nil {
		return e
	}
	if w.Spec.DesiredState != api.DesiredRunning && w.Spec.DesiredState != api.DesiredPaused {
		return errors.New("unsupported desired state")
	}
	if !strings.Contains(r.Config.Image, "@sha256:") || r.Config.RuntimeClass == "" || r.Config.StorageClass == "" {
		return errors.New("digest-pinned image, isolation runtime and storage class required")
	}
	if !r.Network.Capabilities().BypassPrevention {
		return errors.New("network provider cannot prevent HTTPS inspection bypass")
	}
	if e := r.Network.Check(ctx, r.Client); e != nil {
		return e
	}
	sc := &storagev1.StorageClass{}
	if e := r.Get(ctx, types.NamespacedName{Name: r.Config.StorageClass}, sc); e != nil {
		return errors.New("storage class unavailable")
	}
	if sc.ReclaimPolicy == nil || *sc.ReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		return errors.New("storage class must reclaim Delete; retained storage cannot meet automatic removal policy")
	}
	// Runtime existence is checked; operators must qualify its actual isolation before installation.
	runtime := &unstructured.Unstructured{}
	runtime.SetGroupVersionKind(schema.GroupVersionKind{Group: "node.k8s.io", Version: "v1", Kind: "RuntimeClass"})
	if e := r.Get(ctx, types.NamespacedName{Name: r.Config.RuntimeClass}, runtime); e != nil {
		return errors.New("configured isolation runtime unavailable")
	}
	if _, e := r.policyConfiguration(ctx, w, w.Spec.HTTPS); e != nil {
		return e
	}
	hosts, _, e := r.effectiveLAN(ctx, w)
	if e != nil {
		return e
	}
	if e := r.validateLANHosts(hosts); e != nil {
		return e
	}
	if e := r.validateGitHub(w); e != nil {
		return e
	}
	if e := r.validateProviders(ctx, w); e != nil {
		return e
	}
	_, e = r.orchestratorAccess(ctx, w)
	return e
}
func (r *Reconciler) audit(ctx context.Context, w *api.ProjectWorkspace, action string) error {
	return r.auditDetails(ctx, w, action, nil)
}
func (r *Reconciler) auditDetails(ctx context.Context, w *api.ProjectWorkspace, action string, details map[string]string) error {
	name := fmt.Sprintf("audit-%s-%d-%s", strings.ReplaceAll(string(w.UID), "-", ""), w.Generation, action)
	actor := w.Annotations["projects.agentwork.dev/requested-by"]
	if actor == "" {
		actor = "kubernetes-api-client"
	}
	data := map[string]string{"workspace": w.Name, "workspaceUID": string(w.UID), "generation": fmt.Sprint(w.Generation), "action": action, "actor": actor, "time": time.Now().UTC().Format(time.RFC3339)}
	for key, value := range details {
		data[key] = value
	}
	return r.auditLog().Record(ctx, string(w.UID), name, data, "controller")
}

// auditLog is the durable history: PostgreSQL when configured, else the
// audit ConfigMaps in the control namespace (internal/auditlog).
func (r *Reconciler) auditLog() *auditlog.Log {
	if r.AuditLog != nil {
		return r.AuditLog
	}
	return &auditlog.Log{Client: r.Client, Namespace: r.Config.Namespace}
}

// status records the workspace's phase and Ready condition. It is the only
// writer of status.phase; Reconcile picks the phase.
func (r *Reconciler) status(ctx context.Context, w *api.ProjectWorkspace, phase api.Phase, ready bool, reason, message string) error {
	old := w.DeepCopyObject().(*api.ProjectWorkspace)
	previous := meta.FindStatusCondition(w.Status.Conditions, "Ready")
	if !ready && (previous == nil || previous.Reason != reason || previous.Message != message) {
		sum := sha256.Sum256([]byte(reason + "\n" + message))
		if e := r.auditDetails(ctx, w, "condition-"+hex.EncodeToString(sum[:8]), map[string]string{"reason": reason, "message": message}); e != nil {
			return e
		}
	}
	// Lifecycle history goes to Events, not status.audit (deprecated: kept
	// readable, never appended). One Event per transition: a phase change,
	// or a new reason or message on a not-ready condition in the same phase.
	if w.Status.Phase != phase {
		if e := r.audit(ctx, w, "phase-"+strings.ToLower(string(phase))); e != nil {
			return e
		}
		slog.InfoContext(ctx, "workspace phase changed", "workspace_uid", string(w.UID), "generation", w.Generation, "phase", phase, "trace_id", trace.SpanContextFromContext(ctx).TraceID().String())
		from := string(w.Status.Phase)
		if from == "" {
			from = "Requested"
		}
		r.event(w, phaseEventType(phase, reason), reason, ActionChangePhase, fmt.Sprintf("Phase %s -> %s (generation %d): %s", from, phase, w.Generation, message))
	} else if !ready && (previous == nil || previous.Reason != reason || previous.Message != message) {
		r.event(w, phaseEventType(phase, reason), reason, ActionUpdateCondition, fmt.Sprintf("%s (generation %d): %s", phase, w.Generation, message))
	}
	w.Status.Phase = phase
	w.Status.Namespace = namespace(w)
	w.Status.ObservedGeneration = w.Generation
	s := metav1.ConditionFalse
	if ready {
		s = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{Type: "Ready", Status: s, Reason: reason, Message: message, ObservedGeneration: w.Generation})
	if reflect.DeepEqual(old.Status, w.Status) {
		return nil
	}
	return r.Status().Patch(ctx, w, client.MergeFrom(old))
}
func (r *Reconciler) state(ctx context.Context, w *api.ProjectWorkspace) (*corev1.Secret, error) {
	s := &corev1.Secret{}
	key := types.NamespacedName{Namespace: r.Config.Namespace, Name: identity(w)}
	e := r.Get(ctx, key, s)
	if e == nil {
		if e = owner(w, s); e != nil {
			return nil, e
		}
		if string(s.Data["username"]) != identity(w) {
			return nil, errors.New("workspace identity ledger mismatch")
		}
		return s, nil
	}
	if !apierrors.IsNotFound(e) {
		return nil, e
	}
	secret := make([]byte, 32)
	if _, e = rand.Read(secret); e != nil {
		return nil, e
	}
	cert, pkey, e := proxy.GenerateCA()
	if e != nil {
		return nil, e
	}
	s = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: labels(w)}, Data: map[string][]byte{"username": []byte(identity(w)), "password": []byte(hex.EncodeToString(secret)), "ca.crt": cert, "ca.key": pkey}}
	// This durable record precedes any external identity or grant. Never automatically garbage collect it.
	return s, r.Create(ctx, s)
}
func credentials(s *corev1.Secret) forgejo.Credentials {
	return forgejo.Credentials{Username: string(s.Data["username"]), Password: string(s.Data["password"]), Token: string(s.Data["token"])}
}
func (r *Reconciler) ensure(ctx context.Context, w *api.ProjectWorkspace) error {
	if e := r.current(ctx, w); e != nil {
		return e
	}
	if e := r.audit(ctx, w, "grant-requested"); e != nil {
		return e
	}
	s, e := r.state(ctx, w)
	if e != nil {
		return e
	}
	beforeCA := append([]byte(nil), s.Data["ca.crt"]...)
	if e = r.rotateCA(ctx, w, s); e != nil {
		return e
	}
	token, e := r.Host.Grant(ctx, w.Spec.Repository, credentials(s))
	if e != nil {
		return e
	}
	if string(s.Data["token"]) != token {
		old := s.DeepCopy()
		s.Data["token"] = []byte(token)
		if e = r.Patch(ctx, s, client.MergeFrom(old)); e != nil {
			return e
		}
	}
	if e = r.audit(ctx, w, "access-granted"); e != nil {
		return e
	}
	if e = r.current(ctx, w); e != nil {
		return e
	}
	ns := &corev1.Namespace{}
	e = r.Get(ctx, types.NamespacedName{Name: namespace(w)}, ns)
	if apierrors.IsNotFound(e) {
		nslabels := labels(w)
		nslabels["pod-security.kubernetes.io/enforce"] = "restricted"
		nslabels["pod-security.kubernetes.io/enforce-version"] = "v1.34"
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace(w), Labels: nslabels}}
		if e = r.Create(ctx, ns); e != nil {
			return e
		}
	} else if e != nil {
		return e
	} else if e = owner(w, ns); e != nil {
		return e
	}
	if !ns.DeletionTimestamp.IsZero() {
		return errors.New("project namespace is terminating")
	}
	// The controller's own grants in this namespace come first: its project
	// Secrets (read below by modelAccess and objects) need the access binding,
	// and granting the registrar pods/exec passes the RBAC escalation check
	// only if the controller holds it.
	if e = r.ensureProjectAccess(ctx, w); e != nil {
		return e
	}
	if e = r.ensureWorkerExecAccess(ctx, w); e != nil {
		return e
	}
	if e = r.ensureRegistrarAccess(ctx, w); e != nil {
		return e
	}
	if e = r.ensureHubLogsAccess(ctx, w); e != nil {
		return e
	}
	if e = r.ensureGloveHubAccess(ctx, w); e != nil {
		return e
	}
	// Cluster read is granted or revoked before the rest, for the same reason
	// as LAN grants: a revocation must not wait for an unrelated step.
	if e = r.ensureClusterRead(ctx, w); e != nil {
		return e
	}
	// LAN grants apply before the rest of the project objects, so removing one
	// takes effect even while another preparation step is failing.
	if e = r.applyLANHosts(ctx, w); e != nil {
		return e
	}
	// Brokered providers apply early for the same reason: a revocation must
	// not wait for an unrelated preparation step.
	brokered, e := r.applyProviders(ctx, w, providerNames(w), w.Spec.GitHub)
	if e != nil {
		return e
	}
	if w.Spec.DesiredState != api.DesiredPaused {
		if e = r.modelAccess(ctx, w); e != nil {
			return e
		}
	}
	// The deployment's reference list may change while a project runs; only
	// its labelled rules are swapped (reference_rules.go).
	// Approvals (Ask mode) settle first: the policy steps below list the
	// names they need in the network policy (approvals.go).
	approved, e := r.syncApprovals(ctx, w)
	if e != nil {
		return e
	}
	if e = r.syncReferenceRules(ctx, w, approved); e != nil {
		return e
	}
	if e = r.updateAccessPolicy(ctx, w, s, approved); e != nil {
		return e
	}
	restartWorkers, e := r.enrollRepositories(ctx, w, s)
	if e != nil {
		return e
	}
	if e = r.objects(ctx, w, s, brokered, approved); e != nil {
		return e
	}
	if e = r.saveAccessPolicy(ctx, w, s); e != nil {
		return e
	}
	// Refresh workers after proxy/network policy includes the new remotes.
	if restartWorkers {
		if _, err := r.restartWorkersForEnrollment(ctx, w); err != nil {
			return err
		}
	}
	if !bytes.Equal(beforeCA, s.Data["ca.crt"]) {
		return r.restartInspection(ctx, w)
	}
	// Host audit assignment for apc-*/project. No-op while the feed flag is off.
	if e = r.syncAuditAssignmentFeed(ctx, w, true); e != nil {
		return e
	}
	return nil
}
func generationOf(raw []byte) (int, error) {
	if len(raw) == 0 {
		return 1, nil
	}
	n, e := strconv.Atoi(strings.TrimSpace(string(raw)))
	if e != nil || n < 1 || n > 1000 {
		return 0, errors.New("inspection CA generation is invalid")
	}
	return n, nil
}

// rotateCA advances the inspection CA only when the operator annotation increases by one.
// The private key stays in the control ledger and the proxy. Workers receive the public certificate.
func (r *Reconciler) rotateCA(ctx context.Context, w *api.ProjectWorkspace, s *corev1.Secret) error {
	have, e := generationOf(s.Data["ca-generation"])
	if e != nil {
		return e
	}
	want := have
	if raw := strings.TrimSpace(w.Annotations["projects.agentwork.dev/ca-generation"]); raw != "" {
		want, e = generationOf([]byte(raw))
		if e != nil {
			return e
		}
	}
	if want < have {
		return errors.New("inspection CA generation cannot go backwards")
	}
	if want > have+1 {
		return errors.New("inspection CA generation must increase by one")
	}
	if want == have && string(s.Data["ca-generation"]) == strconv.Itoa(have) {
		return nil
	}
	old := s.DeepCopy()
	if want > have {
		cert, key, e := proxy.GenerateCA()
		if e != nil {
			return e
		}
		s.Data["ca.crt"] = cert
		s.Data["ca.key"] = key
	}
	s.Data["ca-generation"] = []byte(strconv.Itoa(want))
	if e = r.Patch(ctx, s, client.MergeFrom(old)); e != nil {
		return e
	}
	if want > have {
		return r.audit(ctx, w, "ca-"+strconv.Itoa(want))
	}
	return nil
}

// legacyGrantRevoked reports a project whose mandatory operator grant is gone:
// its ledger requires model access and model-access does not exist. The
// controller must not recreate model-access with only brokered or API
// provider entries then, or that would mask the revocation.
func (r *Reconciler) legacyGrantRevoked(ctx context.Context, w *api.ProjectWorkspace) error {
	ledger, e := r.state(ctx, w)
	if e != nil {
		return e
	}
	if string(ledger.Data["model-access-required"]) == "true" && string(ledger.Data["independent-model-access"]) != "true" {
		return errors.New("model access was revoked; a valid operator grant is required")
	}
	return nil
}

func (r *Reconciler) modelAccess(ctx context.Context, w *api.ProjectWorkspace) error {
	ledger, e := r.state(ctx, w)
	if e != nil {
		return e
	}
	s := &corev1.Secret{}
	e = r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "model-access"}, s)
	if apierrors.IsNotFound(e) {
		if string(ledger.Data["model-access-required"]) == "true" && string(ledger.Data["independent-model-access"]) != "true" {
			return errors.New("model access was revoked; a valid operator grant is required")
		}
		return nil
	}
	if e != nil {
		return e
	}
	if e = owner(w, s); e != nil {
		return e
	}
	if independentCodex(s.Data) && !brokeredOnly(s.Data) && r.IndependentCodexWorkspaceUID != string(w.UID) {
		return errors.New("independent Codex requires its inspecting gateway binding")
	}
	if e = RejectRefreshMaterial(s.Data); e != nil {
		return e
	}
	if brokeredOnly(s.Data) {
		// Brokered grants never make model access mandatory for the project.
		// A project that moved off an operator grant (its keys removed, the
		// Secret kept) no longer requires one; clearing the mark lets the
		// controller recreate a brokered-only Secret later (legacyGrantRevoked).
		if string(ledger.Data["model-access-required"]) == "true" && string(ledger.Data["independent-model-access"]) != "true" {
			before := ledger.DeepCopy()
			delete(ledger.Data, "model-access-required")
			return r.Patch(ctx, ledger, client.MergeFrom(before))
		}
		return nil
	}
	if string(ledger.Data["model-access-required"]) != "true" || independentCodex(s.Data) && string(ledger.Data["independent-model-access"]) != "true" {
		before := ledger.DeepCopy()
		ledger.Data["model-access-required"] = []byte("true")
		if independentCodex(s.Data) {
			ledger.Data["independent-model-access"] = []byte("true")
		}
		if e = r.Patch(ctx, ledger, client.MergeFrom(before)); e != nil {
			return e
		}
	}
	return nil
}
func (r *Reconciler) restartInspection(ctx context.Context, w *api.ProjectWorkspace) error {
	for _, role := range []string{"worker", "proxy"} {
		var pods corev1.PodList
		if e := r.List(ctx, &pods, client.InNamespace(namespace(w)), client.MatchingLabels{api.OwnerLabel: string(w.UID), "projects.agentwork.dev/role": role}); e != nil {
			return e
		}
		for i := range pods.Items {
			if e := r.Delete(ctx, &pods.Items[i]); e != nil && !apierrors.IsNotFound(e) {
				return e
			}
		}
	}
	return nil
}
func (r *Reconciler) apply(ctx context.Context, w *api.ProjectWorkspace, obj client.Object) error {
	key := client.ObjectKeyFromObject(obj)
	existing := obj.DeepCopyObject().(client.Object)
	e := r.Get(ctx, key, existing)
	if apierrors.IsNotFound(e) {
		return r.Create(ctx, obj)
	}
	if e != nil {
		return e
	}
	if e = owner(w, existing); e != nil {
		return e
	}
	// Controller-owned immutable project configuration is written once. Reject unexpected drift instead of broad adoption.
	switch expected := obj.(type) {
	case *unstructured.Unstructured:
		current := existing.(*unstructured.Unstructured)
		want, _, _ := unstructured.NestedMap(expected.Object, "spec")
		got, _, _ := unstructured.NestedMap(current.Object, "spec")
		if expected.GetKind() == "Sandbox" {
			pod, _, _ := unstructured.NestedMap(got, "podTemplate", "spec")
			var spec corev1.PodSpec
			encoded, e := json.Marshal(pod)
			if e != nil || json.Unmarshal(encoded, &spec) != nil || !safePod(spec) {
				return errors.New("unsafe Sandbox pod configuration drift detected")
			}
			gotCopy, _ := cloneValue(got).(map[string]any)
			wantCopy, _ := cloneValue(want).(map[string]any)
			normalizeSandboxNameservers(gotCopy)
			normalizeSandboxNameservers(wantCopy)
			// Worker telemetry settings arrive with the next worker replacement;
			// they never force a running worker to restart.
			stripTelemetryEnv(gotCopy)
			stripTelemetryEnv(wantCopy)
			gotCopy["operatingMode"] = want["operatingMode"]
			if !contains(gotCopy, wantCopy) {
				return r.replaceWorkspaceImage(ctx, w, current, got, want)
			}
			if e := r.reconcileTelemetryEnv(ctx, w, current, got, want); e != nil {
				return e
			}
			gotNS, _, e := unstructured.NestedStringSlice(got, "podTemplate", "spec", "dnsConfig", "nameservers")
			if e != nil {
				return e
			}
			wantNS, foundNS, e := unstructured.NestedStringSlice(want, "podTemplate", "spec", "dnsConfig", "nameservers")
			if e != nil || !foundNS || len(wantNS) == 0 {
				return errors.New("Sandbox DNS nameservers missing")
			}
			dnsChanged := !reflect.DeepEqual(gotNS, wantNS)
			mode, _, _ := unstructured.NestedString(current.Object, "spec", "operatingMode")
			modeChanged := mode != fmt.Sprint(want["operatingMode"])
			if dnsChanged || modeChanged {
				old := current.DeepCopy()
				if modeChanged {
					_ = unstructured.SetNestedField(current.Object, want["operatingMode"], "spec", "operatingMode")
				}
				if dnsChanged {
					values := make([]any, len(wantNS))
					for i := range wantNS {
						values[i] = wantNS[i]
					}
					if e = unstructured.SetNestedSlice(current.Object, values, "spec", "podTemplate", "spec", "dnsConfig", "nameservers"); e != nil {
						return e
					}
				}
				if e = r.Patch(ctx, current, client.MergeFrom(old)); e != nil {
					return e
				}
			}
			// Restart a worker only when its resolver differs. The claim, namespace and Forgejo identity stay.
			// A retry after a crash still sees the stale pod even if the template patch already landed.
			restarted, e := r.restartStaleDNSWorkers(ctx, w, wantNS)
			if e != nil {
				return e
			}
			if !dnsChanged && !restarted {
				return nil
			}
			sum := sha256.Sum256([]byte(strings.Join(wantNS, ",")))
			return r.audit(ctx, w, "dns-"+hex.EncodeToString(sum[:6]))
		}
		// Spoke HTTPRoute and orca-runtime CNP may gain a public dial; patch
		// their specs. Other Cilium policies stay immutable (drift).
		if expected.GetKind() == "HTTPRoute" || expected.GetKind() == "CiliumNetworkPolicy" && (expected.GetName() == "orca-runtime" || expected.GetName() == ao.ServiceName) {
			if same(got, want) {
				return nil
			}
			old := current.DeepCopy()
			if e := unstructured.SetNestedMap(current.Object, want, "spec"); e != nil {
				return e
			}
			return r.Patch(ctx, current, client.MergeFrom(old))
		}
		// Cell telemetry switched on or off changes only the worker and proxy
		// policies' telemetry-port rules; patch those to the expected spec.
		if !same(got, want) && (expected.GetName() == "worker" || expected.GetName() == "proxy") && same(network.StripTelemetry(got), network.StripTelemetry(want)) {
			old := current.DeepCopy()
			if e := unstructured.SetNestedMap(current.Object, want, "spec"); e != nil {
				return e
			}
			return r.Patch(ctx, current, client.MergeFrom(old))
		}
		if !same(got, want) {
			return errors.New("network policy drift detected")
		}
	case *corev1.Secret:
		current := existing.(*corev1.Secret)
		if !reflect.DeepEqual(current.Data, expected.Data) {
			old := current.DeepCopy()
			current.Data = expected.Data
			return r.Patch(ctx, current, client.MergeFrom(old))
		}
	case *corev1.ConfigMap:
		current := existing.(*corev1.ConfigMap)
		if current.Name == "trust" {
			want := expected.Data["ca.crt"]
			if want == "" || len(expected.Data) != 1 || len(current.Data) != 1 || current.Data["ca.crt"] == "" {
				return errors.New("project configuration drift detected")
			}
			if current.Data["ca.crt"] != want {
				old := current.DeepCopy()
				current.Data = map[string]string{"ca.crt": want}
				return r.Patch(ctx, current, client.MergeFrom(old))
			}
			return nil
		}
		if !reflect.DeepEqual(current.Data, expected.Data) {
			return errors.New("project configuration drift detected")
		}
	case *appsv1.Deployment:
		current := existing.(*appsv1.Deployment)
		if !safePod(current.Spec.Template.Spec) || current.Spec.Replicas != nil && (*current.Spec.Replicas < 0 || *current.Spec.Replicas > 1) {
			return errors.New("proxy deployment drift detected")
		}
		gotSpec := current.Spec.DeepCopy()
		wantSpec := expected.Spec.DeepCopy()
		gotGuard, err := normalizeProxyRuntimeHealth(gotSpec)
		if err != nil {
			return errors.New("proxy runtime health configuration drift detected")
		}
		wantGuard, err := normalizeProxyRuntimeHealth(wantSpec)
		if err != nil {
			return err
		}
		normalizeProxyDrift(gotSpec)
		normalizeProxyDrift(wantSpec)
		// Both directions: a field the controller never sets (an added env,
		// command, probe, init container, host alias or annotation) is drift,
		// not just a changed one. API-server defaults are cleared first.
		if !same(*gotSpec, *wantSpec) || current.Spec.Template.Spec.DNSConfig == nil || expected.Spec.Template.Spec.DNSConfig == nil {
			return errors.New("proxy deployment drift detected")
		}
		if gotGuard != wantGuard {
			if w.Spec.DesiredState != "Paused" {
				return errors.New("pause the project before changing gateway runtime health mode")
			}
			if current.Spec.Replicas == nil || *current.Spec.Replicas != 0 {
				old := current.DeepCopy()
				current.Spec.Replicas = int32p(0)
				if err := r.Patch(ctx, current, client.MergeFrom(old)); err != nil {
					return err
				}
			}
			gone, err := r.processesGone(ctx, w)
			if err != nil {
				return err
			}
			if !gone {
				return errors.New("waiting for project processes before changing gateway runtime health mode")
			}
			old := current.DeepCopy()
			current.Spec = *expected.Spec.DeepCopy()
			return r.Patch(ctx, current, client.MergeFrom(old))
		}
		wantImage, ok := proxyContainerImage(expected.Spec)
		gotImage, gotOK := proxyContainerImage(current.Spec)
		if !ok || !gotOK {
			return errors.New("proxy deployment drift detected")
		}
		dnsChanged := !reflect.DeepEqual(current.Spec.Template.Spec.DNSConfig.Nameservers, expected.Spec.Template.Spec.DNSConfig.Nameservers)
		imageChanged := gotImage != wantImage || relayImageDiffers(current.Spec.Template, wantImage)
		replicasChanged := !reflect.DeepEqual(current.Spec.Replicas, expected.Spec.Replicas)
		// Cell telemetry switched on or off: everything else already matched,
		// so take the expected containers and pod annotations whole.
		if !relayMatches(current.Spec.Template, expected.Spec.Template) {
			return errors.New("proxy deployment drift detected")
		}
		telemetryChanged := !telemetryPartsEqual(current.Spec.Template, expected.Spec.Template)
		revisionChanged := current.Spec.Template.Annotations[proxyRevisionAnnotation] != expected.Spec.Template.Annotations[proxyRevisionAnnotation]
		if dnsChanged || imageChanged || replicasChanged || telemetryChanged || revisionChanged {
			old := current.DeepCopy()
			if telemetryChanged {
				current.Spec.Template.Spec.Containers = append([]corev1.Container{}, expected.Spec.Template.Spec.Containers...)
				current.Spec.Template.Annotations = withScrapeAnnotations(current.Spec.Template.Annotations, expected.Spec.Template.Annotations)
			}
			current.Spec.Replicas = expected.Spec.Replicas
			if revisionChanged {
				if current.Spec.Template.Annotations == nil {
					current.Spec.Template.Annotations = map[string]string{}
				}
				current.Spec.Template.Annotations[proxyRevisionAnnotation] = expected.Spec.Template.Annotations[proxyRevisionAnnotation]
			}
			if dnsChanged {
				current.Spec.Template.Spec.DNSConfig.Nameservers = append([]string{}, expected.Spec.Template.Spec.DNSConfig.Nameservers...)
			}
			if imageChanged {
				for i := range current.Spec.Template.Spec.Containers {
					if name := current.Spec.Template.Spec.Containers[i].Name; name == "proxy" || name == relayContainer {
						current.Spec.Template.Spec.Containers[i].Image = wantImage
					}
				}
			}
			if e = r.Patch(ctx, current, client.MergeFrom(old)); e != nil {
				return e
			}
		}
	case *corev1.ServiceAccount:
		actual := existing.(*corev1.ServiceAccount)
		if actual.AutomountServiceAccountToken == nil || *actual.AutomountServiceAccountToken {
			return errors.New("service account token mounting enabled unexpectedly")
		}
	case *corev1.PersistentVolumeClaim:
		actual := existing.(*corev1.PersistentVolumeClaim)
		if !contains(actual.Spec, expected.Spec) {
			return errors.New("project storage configuration drift detected")
		}
		if actual.Spec.VolumeName != "" {
			var pv corev1.PersistentVolume
			if e = r.Get(ctx, types.NamespacedName{Name: actual.Spec.VolumeName}, &pv); e != nil {
				return e
			}
			if pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
				return errors.New("bound project volume must reclaim Delete")
			}
		}
	case *corev1.Service:
		actual := existing.(*corev1.Service)
		if expected.Spec.ClusterIP != "" && actual.Spec.ClusterIP != expected.Spec.ClusterIP || expected.Spec.ClusterIP == "" && (actual.Spec.ClusterIP == "" || actual.Spec.ClusterIP == corev1.ClusterIPNone) || !contains(actual.Spec.Selector, expected.Spec.Selector) || !contains(actual.Spec.Ports, expected.Spec.Ports) || actual.Spec.Type != corev1.ServiceTypeClusterIP && actual.Spec.Type != "" {
			return errors.New("proxy service drift detected")
		}
	}
	return nil
}
func cloneValue(v any) any {
	encoded, e := json.Marshal(v)
	if e != nil {
		return nil
	}
	var out any
	if json.Unmarshal(encoded, &out) != nil {
		return nil
	}
	return out
}
func normalizeSandboxNameservers(spec map[string]any) {
	_ = unstructured.SetNestedStringSlice(spec, []string{"normalized"}, "podTemplate", "spec", "dnsConfig", "nameservers")
}

// replaceWorkspaceImage updates only reviewed image fields after workers stop.
// Upstream permits podTemplate updates; keep the Sandbox UID and volume intact.
func (r *Reconciler) replaceWorkspaceImage(ctx context.Context, w *api.ProjectWorkspace, current *unstructured.Unstructured, got, want map[string]any) error {
	gotCopy, _ := cloneValue(got).(map[string]any)
	wantCopy, _ := cloneValue(want).(map[string]any)
	if gotCopy == nil || wantCopy == nil {
		return errors.New("Sandbox configuration drift detected")
	}
	normalizeSandboxNameservers(gotCopy)
	normalizeSandboxNameservers(wantCopy)
	normalizeSandboxWorkloadImages(gotCopy)
	normalizeSandboxWorkloadImages(wantCopy)
	stripTelemetryEnv(gotCopy)
	stripTelemetryEnv(wantCopy)
	if r.usesOrchestrator(w) {
		existing, _, e := unstructured.NestedString(gotCopy, "podTemplate", "spec", "hostname")
		if e != nil || existing != "" && existing != w.Name {
			return errors.New("managed T3 hostname drift detected")
		}
		unstructured.RemoveNestedField(gotCopy, "podTemplate", "spec", "hostname")
		unstructured.RemoveNestedField(wantCopy, "podTemplate", "spec", "hostname")
	}
	gotCopy["operatingMode"] = want["operatingMode"]
	if r.usesOrcaSpoke(w) {
		normalizeOrcaSpokeDial(gotCopy)
		normalizeOrcaSpokeDial(wantCopy)
	}
	if !contains(gotCopy, wantCopy) {
		return errors.New("Sandbox configuration drift detected")
	}
	gone, err := r.workerGone(ctx, w)
	if err != nil {
		return err
	}
	if !gone {
		return errors.New("Sandbox configuration drift detected")
	}
	before := current.DeepCopy()
	wantWorkspace, hasWantWorkspace := workspaceContainer(want)
	for _, kind := range []string{"initContainers", "containers"} {
		items, _, err := unstructured.NestedSlice(current.Object, "spec", "podTemplate", "spec", kind)
		if err != nil {
			return err
		}
		for i, raw := range items {
			container, ok := raw.(map[string]any)
			if !ok {
				return errors.New("invalid Sandbox container")
			}
			name, _ := container["name"].(string)
			switch name {
			case "clone":
				container["image"] = r.Config.Image
			case sessionHubLauncher:
				container["image"] = r.Config.sessionHubLauncherImage()
			case sessionHubContainer:
				container["image"] = r.Config.SessionHubImage
			case "workspace":
				container["image"] = r.workerImage(w)
				// The comparison above ignored only telemetry settings in env,
				// so the expected env is safe to take with the new image.
				if env, ok := wantWorkspace["env"].([]any); ok && hasWantWorkspace {
					container["env"] = env
				}
				if r.usesWorkerRuntime(w) && hasWantWorkspace {
					if cmd, ok := wantWorkspace["command"].([]any); ok {
						container["command"] = cmd
					}
					if env, ok := wantWorkspace["env"].([]any); ok {
						container["env"] = env
					}
					if ports, ok := wantWorkspace["ports"].([]any); ok {
						container["ports"] = ports
					}
				}
			}
			items[i] = container
		}
		if err := unstructured.SetNestedSlice(current.Object, items, "spec", "podTemplate", "spec", kind); err != nil {
			return err
		}
	}
	if r.usesOrchestrator(w) {
		if err := unstructured.SetNestedField(current.Object, w.Name, "spec", "podTemplate", "spec", "hostname"); err != nil {
			return err
		}
	}
	if err := r.current(ctx, w); err != nil {
		return err
	}
	if err := r.Patch(ctx, current, client.MergeFrom(before)); err != nil {
		return err
	}
	return errors.New("Sandbox workspace image is being updated with its identity retained")
}

func workspaceContainer(spec map[string]any) (map[string]any, bool) {
	pod, _ := spec["podTemplate"].(map[string]any)
	if pod == nil {
		return nil, false
	}
	body, _ := pod["spec"].(map[string]any)
	if body == nil {
		return nil, false
	}
	items, _ := body["containers"].([]any)
	for _, raw := range items {
		container, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if container["name"] == "workspace" {
			return container, true
		}
	}
	return nil, false
}

// normalizeOrcaSpokeDial ignores pairing dial fields so a public-address roll
// can reuse the reviewed Sandbox update path. ORCA_PUBLIC_ADDRESS is on both
// the clone init container and the workspace container (same env slice).
func normalizeOrcaSpokeDial(spec map[string]any) {
	pod, _ := spec["podTemplate"].(map[string]any)
	if pod == nil {
		return
	}
	body, _ := pod["spec"].(map[string]any)
	if body == nil {
		return
	}
	for _, key := range []string{"initContainers", "containers"} {
		items, _ := body[key].([]any)
		for i, raw := range items {
			container, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if container["name"] == "workspace" {
				container["command"] = []any{"normalized"}
				container["ports"] = []any{}
			}
			env, _ := container["env"].([]any)
			for j, eraw := range env {
				item, ok := eraw.(map[string]any)
				if !ok {
					continue
				}
				if item["name"] == "ORCA_PUBLIC_ADDRESS" {
					item["value"] = "normalized"
					env[j] = item
				}
			}
			items[i] = container
		}
	}
}
func normalizeSandboxWorkloadImages(spec map[string]any) {
	pod, _ := spec["podTemplate"].(map[string]any)
	if pod == nil {
		return
	}
	body, _ := pod["spec"].(map[string]any)
	if body == nil {
		return
	}
	for _, key := range []string{"initContainers", "containers"} {
		items, _ := body[key].([]any)
		for i, raw := range items {
			container, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := container["name"].(string)
			if name == "clone" || name == "workspace" || name == sessionHubContainer || name == sessionHubLauncher {
				container["image"] = "normalized"
				items[i] = container
			}
		}
	}
}
func normalizeProxyDrift(spec *appsv1.DeploymentSpec) {
	stripCellTelemetry(spec)
	clearAPIDefaults(spec)
	spec.Replicas = nil
	if spec.Template.Spec.DNSConfig != nil {
		spec.Template.Spec.DNSConfig.Nameservers = []string{"normalized"}
	}
	for i := range spec.Template.Spec.Containers {
		if spec.Template.Spec.Containers[i].Name == "proxy" {
			spec.Template.Spec.Containers[i].Image = "normalized"
		}
	}
}
func proxyContainerImage(spec appsv1.DeploymentSpec) (string, bool) {
	for _, c := range spec.Template.Spec.Containers {
		if c.Name == "proxy" && c.Image != "" {
			return c.Image, true
		}
	}
	return "", false
}
func (r *Reconciler) restartStaleDNSWorkers(ctx context.Context, w *api.ProjectWorkspace, want []string) (bool, error) {
	var pods corev1.PodList
	if e := r.List(ctx, &pods, client.InNamespace(namespace(w)), client.MatchingLabels{api.OwnerLabel: string(w.UID), "projects.agentwork.dev/role": "worker"}); e != nil {
		return false, e
	}
	restarted := false
	for i := range pods.Items {
		got := []string{}
		if pods.Items[i].Spec.DNSConfig != nil {
			got = pods.Items[i].Spec.DNSConfig.Nameservers
		}
		if reflect.DeepEqual(got, want) {
			continue
		}
		if e := r.Delete(ctx, &pods.Items[i]); e != nil && !apierrors.IsNotFound(e) {
			return restarted, e
		}
		restarted = true
	}
	return restarted, nil
}
func (r *Reconciler) workerGone(ctx context.Context, w *api.ProjectWorkspace) (bool, error) {
	var pods corev1.PodList
	if e := r.List(ctx, &pods, client.InNamespace(namespace(w)), client.MatchingLabels{api.OwnerLabel: string(w.UID), "projects.agentwork.dev/role": "worker"}); e != nil {
		return false, e
	}
	return len(pods.Items) == 0, nil
}
func (r *Reconciler) current(ctx context.Context, w *api.ProjectWorkspace) error {
	now := &api.ProjectWorkspace{}
	if e := r.Get(ctx, client.ObjectKeyFromObject(w), now); e != nil {
		return e
	}
	if now.UID != w.UID || now.Generation != w.Generation || now.Spec.DesiredState != w.Spec.DesiredState || !now.DeletionTimestamp.IsZero() {
		return errors.New("workspace request changed; reconciliation will restart")
	}
	return nil
}
func (r *Reconciler) suspend(ctx context.Context, w *api.ProjectWorkspace) error {
	access, resolveErr := r.orchestratorAccess(ctx, w)
	if e := r.suspendOrchestrators(ctx, w, access, resolveErr); e != nil {
		return e
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(sandboxGVK)
	e := r.Get(ctx, types.NamespacedName{Namespace: namespace(w), Name: "project"}, u)
	if apierrors.IsNotFound(e) {
		return nil
	}
	if e != nil {
		return e
	}
	if e = owner(w, u); e != nil {
		return e
	}
	old := u.DeepCopy()
	_ = unstructured.SetNestedField(u.Object, "Suspended", "spec", "operatingMode")
	return r.Patch(ctx, u, client.MergeFrom(old))
}
func (r *Reconciler) stop(ctx context.Context, w *api.ProjectWorkspace) error {
	// Terminate local execution even if Forgejo is unavailable. Keep retrying external revocation independently.
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(sandboxGVK)
	key := types.NamespacedName{Namespace: namespace(w), Name: "project"}
	e := r.Get(ctx, key, u)
	if e == nil {
		if e = owner(w, u); e != nil {
			return e
		}
		old := u.DeepCopy()
		_ = unstructured.SetNestedField(u.Object, "Suspended", "spec", "operatingMode")
		if e = r.Patch(ctx, u, client.MergeFrom(old)); e != nil {
			return e
		}
	} else if !apierrors.IsNotFound(e) {
		return e
	}
	var pods corev1.PodList
	if e = r.List(ctx, &pods, client.InNamespace(namespace(w)), client.MatchingLabels{api.OwnerLabel: string(w.UID)}); e != nil {
		return e
	}
	for i := range pods.Items {
		if e = r.Delete(ctx, &pods.Items[i]); e != nil && !apierrors.IsNotFound(e) {
			return e
		}
	}
	return nil
}
func (r *Reconciler) remove(ctx context.Context, w *api.ProjectWorkspace) error {
	if e := r.audit(ctx, w, "remove-requested"); e != nil {
		return e
	}
	// Feed failure must not prevent stopping work or revoking external access.
	feedErr := r.syncAuditAssignmentFeed(ctx, w, false)
	stopErr := r.stop(ctx, w)
	var accessErr, clusterReadErr error
	if r.Config.ClusterRead != nil {
		// External access: verified gone before removal reports completion.
		clusterReadErr = r.revokeClusterRead(ctx, w)
	}
	if w.Spec.OrchestratorClassName != "" {
		accessErr = r.removeOrchestrator(ctx, w)
		if r.Access == nil {
			accessErr = errors.Join(accessErr, r.t3HistoryPending(ctx, w))
		}
	} else if r.Access != nil {
		accessErr = r.Access.Remove(ctx, w)
	} else {
		accessErr = r.t3HistoryPending(ctx, w)
	}
	s := &corev1.Secret{}
	e := r.Get(ctx, types.NamespacedName{Namespace: r.Config.Namespace, Name: identity(w)}, s)
	if e == nil {
		if e = owner(w, s); e != nil {
			return e
		}
		if string(s.Data["username"]) != identity(w) {
			return errors.New("workspace identity ledger mismatch")
		}
		if string(s.Data["revoked"]) != "true" {
			if e = r.revokeRepositories(ctx, w); e != nil {
				return e
			}
			if e = r.Host.Revoke(ctx, w.Spec.Repository, credentials(s)); e != nil {
				return e
			}
		}
	} else if !apierrors.IsNotFound(e) {
		return e
	} else { // Missing ledger is safe only when no identity was ever created.
		// Check all generations, since a pause changes generation. An
		// unreadable history is an error, never "no identity".
		granted, e := r.auditLog().Has(ctx, string(w.UID), "access-granted", "grant-requested")
		if e != nil {
			return e
		}
		if granted {
			return errors.New("credential ledger missing; operator recovery required")
		}
	}
	if e := errors.Join(feedErr, stopErr, accessErr, clusterReadErr); e != nil {
		return e
	}
	if e = r.audit(ctx, w, "access-revoked"); e != nil {
		return e
	}
	// Desktop T3/Orca revoke by stored id; do not delete the project namespace
	// while a registrar ledger still shows pending or registered clients.
	if e = r.clientsPending(ctx, w); e != nil {
		return e
	}
	ns := &corev1.Namespace{}
	e = r.Get(ctx, types.NamespacedName{Name: namespace(w)}, ns)
	if e == nil {
		if e = owner(w, ns); e != nil {
			return e
		}
		if ns.DeletionTimestamp.IsZero() {
			// Deleting the namespace is authorized by the project access
			// binding; a project last reconciled by an older controller may
			// not have it yet.
			if e = r.ensureProjectAccess(ctx, w); e != nil {
				return e
			}
			if e = r.Delete(ctx, ns); e != nil {
				return e
			}
		}
		return errors.New("waiting for namespace and processes to terminate")
	}
	if !apierrors.IsNotFound(e) {
		return e
	}
	var pvs corev1.PersistentVolumeList
	if e = r.List(ctx, &pvs); e != nil {
		return e
	}
	for _, pv := range pvs.Items {
		if pv.Spec.ClaimRef != nil && pv.Spec.ClaimRef.Namespace == namespace(w) {
			return errors.New("waiting for storage provisioner to delete project volume")
		}
	}
	// State is kept until the finalizer is removed. A crash cannot lose the revocation identity.
	if e = r.audit(ctx, w, "cleanup-verified"); e != nil {
		return e
	}
	if s.Name != "" && string(s.Data["revoked"]) != "true" {
		old := s.DeepCopy()
		s.Data = map[string][]byte{"revoked": []byte("true"), "username": s.Data["username"]}
		if e = r.Patch(ctx, s, client.MergeFrom(old)); e != nil {
			return e
		}
	}
	// Finalize revoked T3 history the same way. Delete the intent marker first, so an
	// interrupted cleanup leaves a revoked ledger rather than intent without a ledger.
	ledger, marker, e := r.t3History(ctx, w)
	if e != nil {
		return e
	}
	if ledger != nil && !t3Revoked(ledger, string(ledger.Data["state"]), string(ledger.Data["environment-id"])) {
		return nil
	}
	if marker != nil && (ledger != nil || t3Revoked(marker, marker.Data["state"], marker.Data["environment-id"])) {
		if e = r.Delete(ctx, marker); e != nil && !apierrors.IsNotFound(e) {
			return e
		}
	}
	if ledger != nil {
		if e = r.Delete(ctx, ledger); e != nil && !apierrors.IsNotFound(e) {
			return e
		}
	}
	return nil
}

// t3HistoryPending refuses removal while T3 history shows an unrevoked
// environment and no registration manager is running to revoke it.
func (r *Reconciler) t3HistoryPending(ctx context.Context, w *api.ProjectWorkspace) error {
	ledger, marker, e := r.t3History(ctx, w)
	if e != nil {
		return e
	}
	if ledger != nil && !t3Revoked(ledger, string(ledger.Data["state"]), string(ledger.Data["environment-id"])) {
		return fmt.Errorf("T3 Connect ledger exists but registration manager is disabled; revoke the environment on T3, then annotate Secret %s/%s with %s=<its environment-id>", ledger.Namespace, ledger.Name, t3RevokedAnnotation)
	}
	if ledger == nil && marker != nil && !t3Revoked(marker, marker.Data["state"], marker.Data["environment-id"]) {
		return fmt.Errorf("T3 registration history exists but revocation manager is disabled; revoke the environment on T3, then annotate ConfigMap %s/%s with %s=<its environment-id>", marker.Namespace, marker.Name, t3RevokedAnnotation)
	}
	return nil
}

// An operator records a revocation made directly on T3 by setting this annotation
// on the ledger Secret, or on the intent ConfigMap when no ledger remains.
const t3RevokedAnnotation = "projects.agentwork.dev/t3-revoked-externally"

// t3History reads the T3 Connect ledger and intent marker. A missing object is nil.
func (r *Reconciler) t3History(ctx context.Context, w *api.ProjectWorkspace) (*corev1.Secret, *corev1.ConfigMap, error) {
	key := types.NamespacedName{Namespace: r.Config.Namespace, Name: "t3-connect-" + strings.ReplaceAll(string(w.UID), "-", "")}
	ledger := &corev1.Secret{}
	if e := r.Get(ctx, key, ledger); apierrors.IsNotFound(e) {
		ledger = nil
	} else if e != nil {
		return nil, nil, e
	} else if ledger.Labels[api.OwnerLabel] != string(w.UID) {
		return nil, nil, errors.New("T3 registration ledger ownership mismatch")
	}
	marker := &corev1.ConfigMap{}
	if e := r.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: key.Name + "-intent"}, marker); apierrors.IsNotFound(e) {
		marker = nil
	} else if e != nil {
		return nil, nil, e
	} else if marker.Labels[api.OwnerLabel] != string(w.UID) {
		return nil, nil, errors.New("T3 registration audit ownership mismatch")
	}
	return ledger, marker, nil
}

// t3Revoked accepts the registry's revoked state, or an operator annotation that
// names the object's own non-empty environment ID.
func t3Revoked(o metav1.Object, state, environment string) bool {
	return state == "revoked" || (environment != "" && o.GetAnnotations()[t3RevokedAnnotation] == environment)
}
func metadata(w *api.ProjectWorkspace, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: namespace(w), Labels: labels(w)}
}
func int64p(i int64) *int64            { return &i }
func boolp(b bool) *bool               { return &b }
func int32p(i int32) *int32            { return &i }
func fromInt(i int) intstr.IntOrString { return intstr.FromInt(i) }
func contains(got, want any) bool {
	// Normalize numeric representations from typed JSON and dynamic Kubernetes clients.
	norm := func(v any) any { b, _ := json.Marshal(v); var o any; _ = json.Unmarshal(b, &o); return o }
	return subset(norm(got), norm(want))
}
func same(got, want any) bool {
	return contains(got, want) && contains(want, got)
}
func safePod(p corev1.PodSpec) bool {
	if p.HostNetwork || p.HostPID || p.HostIPC || len(p.EphemeralContainers) != 0 || p.ShareProcessNamespace != nil && *p.ShareProcessNamespace {
		return false
	}
	if p.SecurityContext != nil && len(p.SecurityContext.Sysctls) != 0 {
		return false
	}
	containers := append(append([]corev1.Container{}, p.InitContainers...), p.Containers...)
	for _, c := range containers {
		if c.SecurityContext == nil {
			return false
		}
		s := c.SecurityContext
		if s.Capabilities != nil && len(s.Capabilities.Add) != 0 || s.ProcMount != nil && *s.ProcMount != corev1.DefaultProcMount {
			return false
		}
	}
	return true
}
func subset(got, want any) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range w {
			if !subset(g[k], v) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !subset(g[i], w[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(got, want)
	}
}
func (r *Reconciler) objects(ctx context.Context, w *api.ProjectWorkspace, s *corev1.Secret, brokered *brokeredState, approved *approvalState) error {
	ns := namespace(w)
	workerResources, proxyResources, e := r.Config.resources()
	if e != nil {
		return e
	}
	dns, e := r.Network.DNS(ctx, r.Client, ns)
	if e != nil {
		return e
	}
	cfg, e := r.policyConfiguration(ctx, w, w.Spec.HTTPS)
	if e != nil {
		return e
	}
	raw, e := json.Marshal(cfg)
	if e != nil {
		return e
	}
	objects := []client.Object{}
	for _, p := range r.Network.Objects(ns, string(w.UID), networkHosts(cfg, approved), proxy.PlainHosts(cfg.Rules)) {
		objects = append(objects, p)
	}
	gitData := map[string][]byte{"username": s.Data["username"], "token": s.Data["token"]}
	if len(s.Data["projects.json"]) > 0 {
		gitData["projects.json"] = s.Data["projects.json"]
	}
	proxyData := map[string][]byte{"ca.crt": s.Data["ca.crt"], "ca.key": s.Data["ca.key"]}
	if r.Config.ProxyRuntimeGuard && cfg.BrokeredProviders {
		proxyData["provider-access"] = []byte("{}")
	}
	if approved != nil && approved.raw != nil {
		proxyData[proxy.ApprovalsKey] = approved.raw
	}

	if brokered != nil && brokered.managed {
		// applyProviders decided this reconciliation's grants; reuse them so
		// a stale cached model-access can never re-add a revoked grant.
		if brokered.doc != nil {
			if err := validateProviderAccess(brokered.doc); err != nil {
				return err
			}
		}
		maps.Copy(proxyData, proxyProviderData(brokered, cfg.BrokeredProviders, nil))
	} else if cfg.BrokeredProviders {
		var access corev1.Secret
		if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: "model-access"}, &access); err == nil {
			if err := owner(w, &access); err != nil {
				return err
			}
			if raw := access.Data["provider-access"]; len(raw) > 0 {
				if err := validateProviderAccess(raw); err != nil {
					return err
				}
				proxyData["provider-access"] = raw
			}
		} else if !apierrors.IsNotFound(err) {
			return err
		}
	}
	if brokered != nil {
		maps.Copy(proxyData, githubProxyData(brokered.github))
		maps.Copy(proxyData, apiProxyData(brokered.api))
	}
	if r.MuseSubscriptionKeyFile != "" {
		// A missing/revoked subscription key blocks only Muse at the gateway.
		// The next reconciliation consumes renewed trusted-backend material.
		if key, err := os.ReadFile(r.MuseSubscriptionKeyFile); err == nil {
			proxyData["muse-subscription-key"] = bytes.TrimSpace(key)
		}
	}
	if len(cfg.PrivateGitHubRepositories) > 0 {
		if r.GitHubToken == "" {
			return errors.New("private GitHub authorization unavailable")
		}
		proxyData["github-token"] = []byte(r.GitHubToken)
	}
	objects = append(objects, &corev1.ServiceAccount{ObjectMeta: metadata(w, "worker"), AutomountServiceAccountToken: boolp(false)},
		&corev1.Secret{ObjectMeta: metadata(w, "git-identity"), Data: gitData},
		&corev1.Secret{ObjectMeta: metadata(w, "proxy-ca"), Data: proxyData},
		&corev1.ConfigMap{ObjectMeta: metadata(w, "trust"), Data: map[string]string{"ca.crt": string(s.Data["ca.crt"])}},
		&corev1.ConfigMap{ObjectMeta: metadata(w, "proxy-policy"), Data: map[string]string{"policy.json": string(raw)}},
		&corev1.PersistentVolumeClaim{ObjectMeta: metadata(w, "workspace"), Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &r.Config.StorageClass, AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(r.Config.StorageSize)}}}},
	)
	proxyService := &corev1.Service{ObjectMeta: metadata(w, "proxy"), Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, ClusterIP: corev1.ClusterIPNone, Selector: map[string]string{api.OwnerLabel: string(w.UID), "projects.agentwork.dev/role": "proxy"}, Ports: []corev1.ServicePort{{Port: 3128, TargetPort: fromInt(3128), Protocol: corev1.ProtocolTCP}}}}
	serviceProxy := r.Network.Capabilities().ServiceProxy
	if serviceProxy {
		proxyService.Spec.ClusterIP = ""
	}
	if e := r.apply(ctx, w, proxyService); e != nil {
		return e
	}
	proxyAddress := ""
	if serviceProxy {
		var allocated corev1.Service
		if e := r.Get(ctx, client.ObjectKeyFromObject(proxyService), &allocated); e != nil {
			return e
		}
		address, e := netip.ParseAddr(allocated.Spec.ClusterIP)
		if e != nil || !address.IsGlobalUnicast() {
			return errors.New("proxy requires an allocated unicast ClusterIP")
		}
		proxyAddress = address.String()
	}
	security := &corev1.SecurityContext{Privileged: boolp(false), RunAsNonRoot: boolp(true), RunAsUser: int64p(1000), RunAsGroup: int64p(1000), AllowPrivilegeEscalation: boolp(false), ReadOnlyRootFilesystem: boolp(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}
	plabels := labels(w)
	plabels["projects.agentwork.dev/role"] = "proxy"
	proxyDeployment := &appsv1.Deployment{ObjectMeta: metadata(w, "proxy"), Spec: appsv1.DeploymentSpec{Replicas: int32p(1), Selector: &metav1.LabelSelector{MatchLabels: plabels}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: plabels}, Spec: corev1.PodSpec{DNSPolicy: corev1.DNSNone, DNSConfig: dns, AutomountServiceAccountToken: boolp(false), ServiceAccountName: "worker", TerminationGracePeriodSeconds: int64p(1), SecurityContext: &corev1.PodSecurityContext{FSGroup: int64p(1000)}, Containers: []corev1.Container{{Name: "proxy", Image: r.Config.proxyImage(), Args: []string{"proxy"}, SecurityContext: security, Resources: proxyResources, Ports: []corev1.ContainerPort{{ContainerPort: 3128}}, ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: fromInt(3128)}}}, VolumeMounts: []corev1.VolumeMount{{Name: "tls", MountPath: "/tls", ReadOnly: true}, {Name: "policy", MountPath: "/policy", ReadOnly: true}}}}, Volumes: []corev1.Volume{{Name: "tls", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "proxy-ca", DefaultMode: int32p(0440)}}}, {Name: "policy", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "proxy-policy"}}}}}}}}}
	if r.Config.ProxyRuntimeGuard {
		configureProxyRuntimeHealth(proxyDeployment, raw, s.Data["ca.crt"])
	}
	cellTelemetry := network.CellTelemetry(r.Network) != nil
	toolHistory := cellTelemetry && network.ToolHistory(r.Network) != nil
	if cellTelemetry {
		addCellTelemetry(proxyDeployment, r.Config.proxyImage(), security, toolHistory)
	}
	r.Config.ProxyScheduling.Apply(&proxyDeployment.Spec.Template.Spec)
	if w.Spec.DesiredState == api.DesiredPaused {
		proxyDeployment.Spec.Replicas = int32p(0)
	}
	objects = append(objects, proxyDeployment)
	origin := cloneOrigin(r.Config.GitHost, r.Config.ForgejoOrigin)
	u, e := url.Parse(origin)
	if e != nil || u == nil || u.Host == "" {
		return errors.New("git origin required")
	}
	env := []corev1.EnvVar{{Name: "HOME", Value: "/workspace/home"}, {Name: "GIT_ORIGIN", Value: origin}, {Name: "GIT_HOST", Value: u.Host}, {Name: "GIT_REPOSITORY", Value: w.Spec.Repository}, {Name: "GIT_WORK_BRANCH", Value: "agent/" + identity(w)}, {Name: "GIT_TERMINAL_PROMPT", Value: "0"}, {Name: "HTTPS_PROXY", Value: "http://proxy:3128"}, {Name: "https_proxy", Value: "http://proxy:3128"}, {Name: "HTTP_PROXY", Value: "http://proxy:3128"}, {Name: "http_proxy", Value: "http://proxy:3128"}, {Name: "SSL_CERT_FILE", Value: "/workspace/home/ca-bundle.crt"}, {Name: "NODE_EXTRA_CA_CERTS", Value: "/trust/ca.crt"}, {Name: "REQUESTS_CA_BUNDLE", Value: "/workspace/home/ca-bundle.crt"}}
	env = append(env, githubWorkerEnv(w)...)
	env = r.orcaSpokeEnv(w, env)
	env = r.agentOrchestratorEnv(w, env)
	mounts := []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace"}, {Name: "identity", MountPath: "/identity", ReadOnly: true}, {Name: "trust", MountPath: "/trust", ReadOnly: true}, {Name: "model", MountPath: "/run/model", ReadOnly: true}, {Name: "scratch", MountPath: "/tmp"}}
	workerEnv := env
	if cellTelemetry {
		workerEnv = append(append([]corev1.EnvVar{}, env...), workerTelemetryEnv(toolHistory)...)
	}
	workerlabels := labels(w)
	workerlabels["projects.agentwork.dev/role"] = "worker"
	workerImage := r.workerImage(w)
	workerPorts := []corev1.ContainerPort(nil)
	if r.usesOrcaSpoke(w) {
		workerPorts = []corev1.ContainerPort{{Name: "orca", ContainerPort: 6768}}
	}
	if r.usesAgentOrchestrator(w) {
		workerPorts = []corev1.ContainerPort{{Name: "ao", ContainerPort: ao.RemotePort}}
	}
	spec := corev1.PodSpec{DNSPolicy: corev1.DNSNone, DNSConfig: dns, RuntimeClassName: &r.Config.RuntimeClass, AutomountServiceAccountToken: boolp(false), ServiceAccountName: "worker", TerminationGracePeriodSeconds: int64p(5), SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: boolp(true), RunAsUser: int64p(1000), RunAsGroup: int64p(1000), FSGroup: int64p(1000)}, InitContainers: []corev1.Container{{Name: "clone", Image: r.Config.bootstrapImage(), Args: []string{"bootstrap"}, Env: env, SecurityContext: security, Resources: workerResources, VolumeMounts: mounts}}, Containers: []corev1.Container{{Name: "workspace", Image: workerImage, Command: r.workerCommand(w), Env: workerEnv, WorkingDir: "/workspace/repo", SecurityContext: security, Resources: workerResources, VolumeMounts: mounts, Ports: workerPorts, ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"test", "-f", "/workspace/.ready"}}}}}}, Volumes: []corev1.Volume{{Name: "workspace", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "workspace"}}}, {Name: "identity", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "git-identity", DefaultMode: int32p(0440)}}}, {Name: "trust", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "trust"}}}}, {Name: "model", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "model-access", Optional: boolp(true), DefaultMode: int32p(0440)}}}, {Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}}
	if serviceProxy {
		spec.HostAliases = []corev1.HostAlias{{IP: proxyAddress, Hostnames: []string{"proxy"}}}
	}
	if r.usesOrchestrator(w) {
		spec.Hostname = w.Name
	}
	if svc := r.orcaSpokeService(w); svc != nil {
		objects = append(objects, svc)
	}
	if route := r.orcaSpokeRoute(w); route != nil {
		objects = append(objects, route)
	}
	if policy := r.orcaSpokeIngressPolicy(w); policy != nil {
		objects = append(objects, policy)
	}
	if svc := r.agentOrchestratorService(w); svc != nil {
		objects = append(objects, svc)
	}
	if route := r.agentOrchestratorRoute(w); route != nil {
		objects = append(objects, route)
	}
	if policy := r.agentOrchestratorIngressPolicy(w); policy != nil {
		objects = append(objects, policy)
	}
	if r.usesClusterRead(w) {
		addClusterRead(&spec, r.Config.ClusterRead)
	}
	if r.usesSessionHub(w) {
		if !r.Config.SessionHubEnabled {
			return errSessionHubOff
		}
		hubSecret, e := r.sessionHubSecretFor(ctx, w)
		if e != nil {
			return e
		}
		objects = append(objects, hubSecret)
		addSessionHub(&spec, r.Config.SessionHubImage, r.Config.sessionHubLauncherImage(), spec.Containers[0], env, security)
	}
	r.Config.WorkerScheduling.Apply(&spec)
	b, e := json.Marshal(spec)
	if e != nil {
		return e
	}
	var podspec map[string]any
	if e = json.Unmarshal(b, &podspec); e != nil {
		return e
	}
	sandbox := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox", "metadata": map[string]any{"name": "project", "namespace": ns, "labels": map[string]any{api.OwnerLabel: string(w.UID)}}, "spec": map[string]any{"operatingMode": string(w.Spec.DesiredState), "podTemplate": map[string]any{"metadata": map[string]any{"labels": stringMap(workerlabels)}, "spec": podspec}}}}
	if w.Spec.DesiredState == api.DesiredPaused {
		_ = unstructured.SetNestedField(sandbox.Object, "Suspended", "spec", "operatingMode")
	}
	objects = append(objects, sandbox)
	for _, obj := range objects {
		if e = r.apply(ctx, w, obj); e != nil {
			return e
		}
	}
	// Standard NetworkPolicy is additive. An extra allow in the project
	// namespace would widen worker or proxy access, so the native provider
	// accepts only its own two policies. Cluster-scoped policy is outside
	// this check and still requires dataplane qualification.
	if serviceProxy {
		if e = r.rejectExtraNetworkPolicies(ctx, w); e != nil {
			return e
		}
	}
	return nil
}
func (r *Reconciler) rejectExtraNetworkPolicies(ctx context.Context, w *api.ProjectWorkspace) error {
	var list networkingv1.NetworkPolicyList
	if e := r.List(ctx, &list, client.InNamespace(namespace(w))); e != nil {
		return e
	}
	seen := map[string]bool{}
	for i := range list.Items {
		item := &list.Items[i]
		name := item.Name
		if item.Labels[api.OwnerLabel] != string(w.UID) || (name != "worker" && name != "proxy") {
			return errors.New("additional network policy detected")
		}
		seen[name] = true
	}
	if len(list.Items) != 2 || !seen["worker"] || !seen["proxy"] {
		return errors.New("additional network policy detected")
	}
	return nil
}
func stringMap(m map[string]string) map[string]any {
	o := map[string]any{}
	for k, v := range m {
		o[k] = v
	}
	return o
}
