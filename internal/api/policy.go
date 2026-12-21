package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/windlass-dev/windlass/internal/policy"
)

type policyDTO struct {
	Project  string           `json:"project"`
	Findings []policy.Finding `json:"findings"`
	Silenced []policy.Finding `json:"silenced"`
	// Notes say what the check could not read.
	Notes []string `json:"notes"`
	// Blocking is whether a check that refuses on findings would refuse.
	// Deploys never do.
	Blocking bool `json:"blocking"`
}

// handleProjectPolicy runs the compose policy check. It reads files and
// runs compose config, nothing more, so every role may ask.
func (a *API) handleProjectPolicy(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if _, err := a.Projects.Get(r.Context(), name); err != nil {
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	cfg, err := a.Agent.Compose().Config(r.Context(), name)
	if err != nil {
		writeError(w, http.StatusBadGateway, "policy_unavailable", err.Error())
		return
	}
	report := a.Projects.Policy(r.Context(), name, cfg)
	writeJSON(w, http.StatusOK, policyDTO{Project: name, Findings: report.Findings,
		Silenced: report.Silenced, Notes: report.Notes, Blocking: report.Blocking()})
}
