package platform

import (
	"encoding/json"
	"errors"
	"net/http"
)

type PlanEvidence struct {
	RunID              string         `json:"runId"`
	PlanDigest         string         `json:"planDigest"`
	ResourceCount      int            `json:"resourceCount"`
	UnchangedResources []string       `json:"unchangedResources"`
	PublishedPlan      *PublishedPlan `json:"publishedPlan,omitempty"`
}

type PublishedPlan struct {
	FormatVersion string                  `json:"format_version"`
	Resources     []PublishedResourcePlan `json:"resource_changes"`
}

type PublishedResourcePlan struct {
	Address string `json:"address"`
	Mode    string `json:"mode,omitempty"`
	Type    string `json:"type,omitempty"`
	Name    string `json:"name,omitempty"`
	Change  struct {
		Actions []string        `json:"actions"`
		Before  json.RawMessage `json:"before,omitempty"`
		After   json.RawMessage `json:"after,omitempty"`
	} `json:"change"`
}

func savedPlan(raw []byte, changes []Change) (*PublishedPlan, error) {
	// Only identity and actions are retained from the engine artifact. Values
	// come from the public projection captured with this run.
	var plan PublishedPlan
	if err := json.Unmarshal(raw, &plan); err != nil || plan.FormatVersion == "" {
		return nil, errors.New("saved plan inventory is invalid")
	}
	public := make(map[string]Change, len(changes))
	for _, change := range changes {
		public[change.Address] = change
	}
	for i := range plan.Resources {
		resource := &plan.Resources[i]
		resource.Change.Before, resource.Change.After = nil, nil
		if change, ok := public[resource.Address]; ok {
			resource.Change.Before, resource.Change.After = change.Before, change.After
		}
	}
	if plan.Resources == nil {
		plan.Resources = []PublishedResourcePlan{}
	}
	return &plan, nil
}

func (s *Server) planEvidence(w http.ResponseWriter, r *http.Request, run Run) {
	if run.PlanDigest == "" {
		apiError(w, http.StatusConflict, "a saved plan has not been generated for this run")
		return
	}
	raw, err := s.Store.Artifact(r.Context(), run.ID, "plan-json")
	if s.failure(w, err) {
		return
	}
	plan, err := savedPlan(raw, run.Changes)
	if s.failure(w, err) {
		return
	}
	unchanged := []string{}
	for _, resource := range plan.Resources {
		if len(resource.Change.Actions) == 1 && resource.Change.Actions[0] == "no-op" {
			unchanged = append(unchanged, resource.Address)
		}
	}
	writeJSON(w, http.StatusOK, PlanEvidence{
		RunID: run.ID, PlanDigest: run.PlanDigest, ResourceCount: len(plan.Resources), UnchangedResources: unchanged, PublishedPlan: plan,
	})
}
