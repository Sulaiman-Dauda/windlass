package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/auth"
	"github.com/windlass-dev/windlass/internal/deploy"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/store/db"
)

type deploymentDTO struct {
	ID          int64  `json:"id"`
	Number      int64  `json:"number"`
	Status      string `json:"status"`
	TriggeredBy string `json:"triggered_by"`
	GitCommit   string `json:"git_commit,omitempty"`
	Error       string `json:"error,omitempty"`
	// FailedStep, ExitCode and ErrorLine describe a failed deployment: the
	// step it stopped in, the failing command's exit code, and the line of
	// output to show first.
	FailedStep string `json:"failed_step,omitempty"`
	ExitCode   *int64 `json:"exit_code,omitempty"`
	ErrorLine  string `json:"error_line,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
	CreatedAt  string `json:"created_at"`
	// PromotedFromNumber is the staging deployment this one promoted.
	PromotedFromNumber int64 `json:"promoted_from_number,omitempty"`
}

func toDeploymentDTO(d db.Deployment) deploymentDTO {
	var exitCode *int64
	if d.ExitCode.Valid {
		exitCode = &d.ExitCode.Int64
	}
	return deploymentDTO{
		ExitCode:    exitCode,
		ID:          d.ID,
		Number:      d.Number,
		Status:      d.Status,
		TriggeredBy: d.TriggeredBy,
		GitCommit:   d.GitCommit.String,
		Error:       d.Error.String,
		FailedStep:  d.FailedStep.String,
		ErrorLine:   d.ErrorLine.String,
		StartedAt:   d.StartedAt.String,
		FinishedAt:  d.FinishedAt.String,
		CreatedAt:   d.CreatedAt,
	}
}

// deploymentDTO is toDeploymentDTO with the number of the staging
// deployment a promotion came from, which belongs to another project.
func (a *API) deploymentDTO(ctx context.Context, d db.Deployment) deploymentDTO {
	dto := toDeploymentDTO(d)
	if d.PromotedFrom.Valid {
		if from, err := a.Queries.GetDeploymentByID(ctx, d.PromotedFrom.Int64); err == nil {
			dto.PromotedFromNumber = from.Number
		}
	}
	return dto
}

func (a *API) deploymentRoutes(r chi.Router) {
	r.Get("/", a.handleListDeployments)
	r.Get("/waiting", a.handleGetWaiting)
	r.Get("/{number}", a.handleGetDeployment)
	r.Get("/{number}/events", a.handleDeploymentEvents)
	r.Get("/{number}/tag-suggestion", a.handleTagSuggestion)
	// RequireDeployer, not RequireRole("member"): a deploy token may use
	// these, and nothing else that writes.
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireDeployer)
		r.Post("/", a.handleCreateDeployment)
		r.Delete("/waiting", a.handleCancelWaiting)
		r.Post("/{number}/rollback", a.handleRollback)
		r.Post("/{number}/promote", a.handlePromote)
	})
}

// handleTagSuggestion offers the nearest existing tags when a deployment
// failed on an image tag Docker Hub does not have. Read-only.
func (a *API) handleTagSuggestion(w http.ResponseWriter, r *http.Request) {
	d, ok := a.resolveDeployment(w, r)
	if !ok {
		return
	}
	sug, err := a.Deploy.TagSuggestions(r.Context(), d)
	switch {
	case errors.Is(err, deploy.ErrNoTagSuggestion):
		writeError(w, http.StatusNotFound, "no_suggestion", err.Error())
	case err != nil:
		writeError(w, http.StatusBadGateway, "docker_hub_unavailable", err.Error())
	default:
		writeJSON(w, http.StatusOK, map[string]any{"images": sug})
	}
}

func (a *API) handleCreateDeployment(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	d, waiting, err := a.Deploy.DeployOrQueue(r.Context(), name, "manual")
	var adoption *projects.AdoptionError
	switch {
	case errors.As(err, &adoption):
		writeError(w, http.StatusConflict, "adoption_conflict", adoption.Error())
		return
	case errors.Is(err, projects.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	case err != nil:
		a.internalError(w, "create deployment", err)
		return
	}
	user, _ := auth.UserFrom(r.Context())
	if waiting != nil {
		a.Audit.Write(r.Context(), user.ID, "deployment.queue", "project", name, remoteIP(r),
			map[string]int{"requests": waiting.Requests})
		writeJSON(w, http.StatusAccepted, map[string]any{"waiting": waiting})
		return
	}
	a.Audit.Write(r.Context(), user.ID, "deployment.create", "project", name, remoteIP(r),
		map[string]int64{"number": d.Number})
	writeJSON(w, http.StatusCreated, toDeploymentDTO(d))
}

// handleGetWaiting answers {"waiting": null} when nothing waits.
func (a *API) handleGetWaiting(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if _, err := a.Projects.Get(r.Context(), name); errors.Is(err, projects.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	} else if err != nil {
		a.internalError(w, "get project", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"waiting": a.Deploy.WaitingFor(name)})
}

// handleCancelWaiting drops the waiting deploy. A running deployment is
// never cancelled here.
func (a *API) handleCancelWaiting(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	dropped, err := a.Deploy.CancelWaiting(name)
	if errors.Is(err, deploy.ErrNothingWaiting) {
		writeError(w, http.StatusNotFound, "nothing_waiting", err.Error())
		return
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "deployment.queue_cancel", "project", name, remoteIP(r),
		map[string]int{"requests": dropped.Requests})
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": dropped})
}

func (a *API) handleListDeployments(w http.ResponseWriter, r *http.Request) {
	list, err := a.Deploy.List(r.Context(), chi.URLParam(r, "name"), 50)
	if err != nil {
		a.internalError(w, "list deployments", err)
		return
	}
	out := make([]deploymentDTO, 0, len(list))
	for _, d := range list {
		out = append(out, a.deploymentDTO(r.Context(), d))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) resolveDeployment(w http.ResponseWriter, r *http.Request) (db.Deployment, bool) {
	number, err := strconv.ParseInt(chi.URLParam(r, "number"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid deployment number")
		return db.Deployment{}, false
	}
	d, err := a.Deploy.Get(r.Context(), chi.URLParam(r, "name"), number)
	if errors.Is(err, deploy.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "deployment not found")
		return db.Deployment{}, false
	}
	if err != nil {
		a.internalError(w, "get deployment", err)
		return db.Deployment{}, false
	}
	return d, true
}

func (a *API) handleGetDeployment(w http.ResponseWriter, r *http.Request) {
	d, ok := a.resolveDeployment(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, a.deploymentDTO(r.Context(), d))
}

func (a *API) handleDeploymentEvents(w http.ResponseWriter, r *http.Request) {
	d, ok := a.resolveDeployment(w, r)
	if !ok {
		return
	}
	a.streamDeploymentEvents(w, r, d.ID, lastEventID(r))
}

// ---------------------------------------------------------------------------
// Project actions (start/stop/restart), direct compose operations, no
// deployment record; these don't change what is deployed, only whether it
// runs.

func (a *API) handleProjectAction(w http.ResponseWriter, r *http.Request) {
	a.projectAction(w, r, chi.URLParam(r, "action"))
}

// handleRestartProject is restart on its own route, so a deploy token can
// restart a project without being able to start or stop it.
func (a *API) handleRestartProject(w http.ResponseWriter, r *http.Request) {
	a.projectAction(w, r, "restart")
}

func (a *API) projectAction(w http.ResponseWriter, r *http.Request, action string) {
	name := chi.URLParam(r, "name")

	if _, err := a.Projects.Get(r.Context(), name); err != nil {
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}

	// A start or restart must not bring up a container on a volume a
	// restore is changing; a stop is always allowed.
	if action == "start" || action == "restart" {
		done, err := a.Deploy.BeginStart(name)
		if err != nil {
			writeError(w, http.StatusConflict, "conflict", err.Error())
			return
		}
		defer done()
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	var err error
	switch action {
	case "start":
		err = a.Agent.Compose().Up(ctx, agentUpReq(name), nil)
	case "stop":
		err = a.Agent.Compose().Stop(ctx, name, nil)
	case "restart":
		err = a.Agent.Compose().Restart(ctx, name, nil)
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown action")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "compose_failed", err.Error())
		return
	}

	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "project."+action, "project", name, remoteIP(r), nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleProjectServices reports live service status from compose ps.
func (a *API) handleProjectServices(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if _, err := a.Projects.Get(r.Context(), name); err != nil {
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	statuses, err := a.Agent.Compose().PS(r.Context(), name)
	if err != nil {
		// Compose unavailable or never deployed, an empty list with a note
		// beats a 500 (graceful degradation).
		writeJSON(w, http.StatusOK, map[string]any{"services": []any{}, "note": err.Error()})
		return
	}
	// A successful compose ps with no containers may be represented by a nil
	// Go slice. Encode it as [] rather than null so API clients can always
	// treat services as a collection.
	if statuses == nil {
		statuses = []agent.ServiceStatus{}
	}
	if config, configErr := a.Agent.Compose().Config(r.Context(), name); configErr == nil {
		for i := range statuses {
			if service, ok := config.Services[statuses[i].Service]; ok {
				statuses[i].MemoryLimit = service.MemoryLimit
				statuses[i].CPULimit = service.CPULimit
				statuses[i].ContainerPorts = service.ContainerPorts
			}
		}
	}
	if r.URL.Query().Get("stats") == "1" {
		a.addServiceMemory(r.Context(), statuses)
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": statuses})
}

// addServiceMemory fills MemoryBytes for running containers. Stats are an
// extra, so a failed read leaves the services list as it was.
func (a *API) addServiceMemory(ctx context.Context, statuses []agent.ServiceStatus) {
	var names []string
	for _, s := range statuses {
		if s.State == "running" {
			names = append(names, s.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	stats, err := a.Agent.Docker().Stats(ctx, names, false)
	if err != nil {
		a.Logger.Warn("services: container stats", "error", err)
		return
	}
	byName := make(map[string]uint64, len(stats))
	for _, st := range stats {
		byName[st.ContainerID] = st.MemoryBytes
	}
	for i := range statuses {
		statuses[i].MemoryBytes = byName[statuses[i].Name]
	}
}
