package api

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/windlass-dev/windlass/internal/auth"
)

type deploySettings struct {
	TagSuggestions bool `json:"tag_suggestions"`
}

// saveSwitch handles the save of one on/off setting: a body of exactly
// field, which is required, saved with save and audited under action and
// target. It answers any error itself and reports whether it saved.
func (a *API) saveSwitch(w http.ResponseWriter, r *http.Request, field, action, target string,
	save func(context.Context, bool) error) bool {
	var body map[string]*bool
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return false
	}
	on := body[field]
	if on == nil {
		writeError(w, http.StatusBadRequest, "bad_request", field+" is required")
		return false
	}
	if len(body) > 1 {
		writeError(w, http.StatusBadRequest, "bad_request", field+" is the only field")
		return false
	}
	if err := save(r.Context(), *on); err != nil {
		a.internalError(w, "save "+field, err)
		return false
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, action, "system", target, remoteIP(r), map[string]bool{field: *on})
	return true
}

// handleGetDeploySettings serves the deploy settings.
func (a *API) handleGetDeploySettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, deploySettings{TagSuggestions: a.Deploy.TagSuggestEnabled(r.Context())})
}

// handleSetDeploySettings saves whether a failed deploy looks up nearby
// tags on Docker Hub. The field is required.
func (a *API) handleSetDeploySettings(w http.ResponseWriter, r *http.Request) {
	if a.saveSwitch(w, r, "tag_suggestions", "system.deploy_settings", "deploy", a.Deploy.SetTagSuggestEnabled) {
		a.handleGetDeploySettings(w, r)
	}
}
