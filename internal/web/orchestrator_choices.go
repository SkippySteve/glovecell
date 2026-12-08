package web

import (
	"context"
	"net/http"
	"sort"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
)

// defaultOrchestrator is the client a new sandbox gets unless the operator picks
// another one, when this installation offers it under Glovecell's own Orca
// controller (a class merely named "orca" is not preselected).
const (
	defaultOrchestrator           = "orca"
	defaultOrchestratorController = "projects.agentwork.dev/orca"
)

// orchestratorChoice is one OrchestratorClass a new sandbox may name.
type orchestratorChoice struct {
	Name           string `json:"name"`
	ControllerName string `json:"controllerName"`
}

// orchestratorChoices lists the OrchestratorClasses a new sandbox may name: those
// whose controller reports Accepted for their current generation. A class the
// controller does not run, or has not yet checked, is left out, because the
// client is fixed at creation and a sandbox naming it would stay Blocked.
func (s *Server) orchestratorChoices(ctx context.Context) ([]orchestratorChoice, error) {
	var classes api.OrchestratorClassList
	if e := s.Client.List(ctx, &classes); e != nil {
		return nil, e
	}
	out := []orchestratorChoice{}
	for _, c := range classes.Items {
		accepted := meta.FindStatusCondition(c.Status.Conditions, api.OrchestratorClassAccepted)
		if accepted == nil || accepted.Status != "True" || accepted.ObservedGeneration != c.Generation {
			continue
		}
		out = append(out, orchestratorChoice{Name: c.Name, ControllerName: c.Spec.ControllerName})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// orchestratorAvailable reports whether name is one of the classes a new sandbox may name.
func (s *Server) orchestratorAvailable(ctx context.Context, name string) (bool, error) {
	choices, e := s.orchestratorChoices(ctx)
	if e != nil {
		return false, e
	}
	for _, c := range choices {
		if c.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// listOrchestratorClasses is GET /api/v1/orchestrator-classes: the agent
// clients the New sandbox form offers.
// Default is the client the form preselects ("" when Orca is not offered).
// Empty says what a sandbox without a client gets: the deployment default,
// T3 Connect when it is enabled, otherwise no client at all.
func (s *Server) listOrchestratorClasses(w http.ResponseWriter, r *http.Request) {
	choices, e := s.orchestratorChoices(r.Context())
	if e != nil {
		http.Error(w, "orchestrator classes unavailable", http.StatusServiceUnavailable)
		return
	}
	def := ""
	for _, c := range choices {
		if c.Name == defaultOrchestrator && c.ControllerName == defaultOrchestratorController {
			def = defaultOrchestrator
		}
	}
	empty := "none"
	if s.T3Connect {
		empty = "t3"
	}
	writeJSON(w, map[string]any{"classes": choices, "default": def, "empty": empty})
}
