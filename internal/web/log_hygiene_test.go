package web

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/hubadmin"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/hubspoke"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/telemetry"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// The controller handles pairing offers, sign-ins and tokens, and its
// container logs may be collected. These tests drive the pairing handlers with
// fake secrets and fail if any of them reaches log output.
//
// Fixtures are fake and assembled at run time so scanners never see a literal.
var (
	hygieneCode   = "fixture-" + strings.Repeat("c0de", 4)
	hygieneOffer  = "orca://pair?code=" + hygieneCode
	hygieneCookie = "__Host-session=" + hygieneCode
)

// captureLogs sets the process logger for one test. With redact false the
// output is exactly what the handlers wrote; with redact true it is what the
// controller's own logger (main.go) would emit.
func captureLogs(t *testing.T, redact bool) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	var h slog.Handler = slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	if redact {
		h = telemetry.NewRedactingHandler(h)
	}
	old := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func assertNoSecret(t *testing.T, logs string) {
	t.Helper()
	for _, secret := range []string{hygieneCode, hygieneOffer, "orca://pair"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("sensitive value reached log output: %s", logs)
		}
	}
}

func hygieneSpokeServer(offerErr bool) *Server {
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	workspace := &api.ProjectWorkspace{ObjectMeta: metav1.ObjectMeta{Name: "cell", Namespace: "control", UID: types.UID("uid-1")}, Spec: api.WorkspaceSpec{OrchestratorClassName: "orca"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "apc-uid1", Labels: map[string]string{api.OwnerLabel: "uid-1", "projects.agentwork.dev/role": "worker"}}}
	return &Server{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(workspace, pod).Build(), Namespace: "control", OrcaPairing: &OrcaPairing{HubSpoke: true, Domain: "orca.example.invalid", OfferFrom: func(context.Context, *api.ProjectWorkspace, *corev1.Pod) (hubspoke.Offer, error) {
		if offerErr {
			return hubspoke.Offer{}, errors.New("orca environment add: " + hygieneOffer)
		}
		return hubspoke.Offer{URL: hygieneOffer, Scope: "runtime"}, nil
	}}}
}

func TestPairingHandlersNeverLogOffers(t *testing.T) {
	for _, redact := range []bool{false, true} {
		for _, offerErr := range []bool{false, true} {
			buf := captureLogs(t, redact)
			s := hygieneSpokeServer(offerErr)
			req := httptest.NewRequest("POST", "/api/v1/workspaces/cell/orca-pairing?code="+hygieneCode, nil)
			req.Header.Set("Authorization", "Bearer "+hygieneCode)
			req.Header.Set("Cookie", hygieneCookie)
			req.SetPathValue("name", "cell")
			req = req.WithContext(context.WithValue(req.Context(), authKey{}, "oidc"))
			s.mintOrcaPairing(httptest.NewRecorder(), req)
			assertNoSecret(t, buf.String())
		}
	}

	for _, redact := range []bool{false, true} {
		buf := captureLogs(t, redact)
		backend := &fakeHub{offer: hubadmin.Offer{Available: true, Endpoint: "wss://hub.example.invalid", PairingURL: hygieneOffer, DeviceID: "phone-1", ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), QRDataURL: "data:image/png;base64," + hygieneCode}}
		s := &Server{Hub: &Hub{Backend: backend, Endpoint: "wss://hub.example.invalid"}, OIDC: &OIDC{}}
		req := httptest.NewRequest("POST", "/api/v1/hub/pairing?code="+hygieneCode, nil)
		req.Header.Set("Cookie", hygieneCookie)
		req = req.WithContext(context.WithValue(context.WithValue(req.Context(), actorKey{}, "https://auth.example.invalid#operator"), authKey{}, "oidc"))
		s.mintHubPairing(httptest.NewRecorder(), req)
		assertNoSecret(t, buf.String())
	}
}

// A rejected pairing request must not echo the offer either: the redacting
// handler is the last defence for errors that wrap CLI output.
func TestRedactingLoggerCatchesPairingOfferInError(t *testing.T) {
	buf := captureLogs(t, true)
	slog.Error("hubspoke enroll", "workspace", "cell", "error", errors.New("exit status 1: "+hygieneOffer))
	slog.Warn("sign-in rejected "+hygieneCookie, "pairing_code", hygieneCode)
	assertNoSecret(t, buf.String())
	if strings.Contains(buf.String(), hygieneCookie) {
		t.Fatalf("cookie reached log output: %s", buf.String())
	}
}
