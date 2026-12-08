package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// orchestratorClass builds a class with an Accepted condition, observed at
// observed (the class's generation is 2).
func orchestratorClass(name, accepted string, observed int64) *api.OrchestratorClass {
	c := &api.OrchestratorClass{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 2}, Spec: api.OrchestratorClassSpec{ControllerName: "projects.agentwork.dev/" + name}}
	if accepted != "" {
		c.Status.Conditions = []metav1.Condition{{Type: api.OrchestratorClassAccepted, Status: metav1.ConditionStatus(accepted), Reason: "Test", ObservedGeneration: observed, LastTransitionTime: metav1.Now()}}
	}
	return c
}

func orchestratorServer(t *testing.T, t3 bool, classes ...*api.OrchestratorClass) (*Server, http.Handler) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = api.AddToScheme(scheme)
	b := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&api.OrchestratorClass{})
	for _, c := range classes {
		b = b.WithObjects(c)
	}
	s := &Server{Client: b.Build(), Host: host{}, Namespace: "control", Owner: "steve", Password: strings.Repeat("a", 32), Origin: "https://projects.example.com", AllowBasic: true, T3Connect: t3}
	h, e := s.Handler()
	if e != nil {
		t.Fatal(e)
	}
	return s, h
}

func call(h http.Handler, password, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+password)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Only classes the controller accepted for their current generation are
// offered, and Orca is preselected only when it is one of them.
func TestOrchestratorClassesOffered(t *testing.T) {
	s, h := orchestratorServer(t, false,
		orchestratorClass("orca", "True", 2),
		orchestratorClass("ao", "False", 2),
		orchestratorClass("herdr", "True", 1),
		orchestratorClass("t3", "", 0),
		orchestratorClass("command", "True", 2),
	)
	rec := call(h, s.Password, http.MethodGet, "/api/v1/orchestrator-classes", "")
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var got struct {
		Classes []orchestratorChoice `json:"classes"`
		Default string               `json:"default"`
		Empty   string               `json:"empty"`
	}
	if e := json.Unmarshal(rec.Body.Bytes(), &got); e != nil {
		t.Fatal(e)
	}
	if len(got.Classes) != 2 || got.Classes[0].Name != "command" || got.Classes[1].Name != "orca" || got.Default != "orca" || got.Empty != "none" {
		t.Fatalf("%+v", got)
	}

	other := orchestratorClass("orca", "True", 2)
	other.Spec.ControllerName = "example.com/other"
	s, h = orchestratorServer(t, false, other)
	rec = call(h, s.Password, http.MethodGet, "/api/v1/orchestrator-classes", "")
	if e := json.Unmarshal(rec.Body.Bytes(), &got); e != nil || len(got.Classes) != 1 || got.Default != "" {
		t.Fatalf("class named orca under another controller preselected: %+v %v", got, e)
	}

	s, h = orchestratorServer(t, true, orchestratorClass("orca", "False", 2))
	rec = call(h, s.Password, http.MethodGet, "/api/v1/orchestrator-classes", "")
	if e := json.Unmarshal(rec.Body.Bytes(), &got); e != nil || rec.Code != 200 {
		t.Fatal(rec.Code, e)
	}
	if len(got.Classes) != 0 || got.Default != "" || got.Empty != "t3" {
		t.Fatalf("Orca not accepted, T3 Connect on: %+v", got)
	}
}

// A new sandbox may name only an offered class; the class lands in its spec.
func TestCreateWithOrchestratorClass(t *testing.T) {
	s, h := orchestratorServer(t, false, orchestratorClass("orca", "True", 2), orchestratorClass("ao", "False", 2))
	for _, body := range []string{
		`{"name":"refused","repository":"steve/repo","orchestratorClassName":"ao"}`,
		`{"name":"missing","repository":"steve/repo","orchestratorClassName":"herdr"}`,
	} {
		if rec := call(h, s.Password, http.MethodPost, "/api/v1/workspaces", body); rec.Code != 400 {
			t.Fatalf("%s: got %d %s", body, rec.Code, rec.Body.String())
		}
	}
	if rec := call(h, s.Password, http.MethodPost, "/api/v1/workspaces", `{"name":"with-orca","repository":"steve/repo","orchestratorClassName":"orca"}`); rec.Code != 201 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if rec := call(h, s.Password, http.MethodPost, "/api/v1/workspaces", `{"name":"without","repository":"steve/repo"}`); rec.Code != 201 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	for name, want := range map[string]string{"with-orca": "orca", "without": ""} {
		stored := &api.ProjectWorkspace{}
		if e := s.Client.Get(context.Background(), types.NamespacedName{Namespace: "control", Name: name}, stored); e != nil {
			t.Fatal(e)
		}
		if stored.Spec.OrchestratorClassName != want {
			t.Fatalf("%s: class %q, want %q", name, stored.Spec.OrchestratorClassName, want)
		}
	}
	for _, name := range []string{"refused", "missing"} {
		if e := s.Client.Get(context.Background(), types.NamespacedName{Namespace: "control", Name: name}, &api.ProjectWorkspace{}); e == nil {
			t.Fatalf("%s was created", name)
		}
	}
}
