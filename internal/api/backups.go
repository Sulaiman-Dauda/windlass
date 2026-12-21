package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/auth"
	"github.com/windlass-dev/windlass/internal/backups"
	"github.com/windlass-dev/windlass/internal/deploy"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/store/db"
)

type backupDTO struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	Destination string `json:"destination"`
	Size        int64  `json:"size"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	// DBDump is included, failed or none; absent for a backup taken before
	// Windlass recorded it, when the panel cannot say.
	DBDump      string `json:"db_dump,omitempty"`
	DBDumpError string `json:"db_dump_error,omitempty"`
	// SkippedPaths are the project paths the archive left out, each with
	// why. A restore keeps them as they are.
	SkippedPaths []agent.SkippedPath `json:"skipped_paths,omitempty"`
	// Volumes are the project's named volumes and what the backup did with
	// each; absent for a backup taken before Windlass copied volumes.
	Volumes []agent.VolumeResult `json:"volumes,omitempty"`
	// Verify is what the check of the database dump found: verified,
	// unverified, not_run or nothing; absent when no check was asked for.
	Verify       string `json:"verify,omitempty"`
	VerifyDetail string `json:"verify_detail,omitempty"`
	VerifyTables *int64 `json:"verify_tables,omitempty"`
	VerifyRows   *int64 `json:"verify_rows,omitempty"`
	// SHA256 is the archive's hash as written; a restore checks it.
	SHA256 string `json:"sha256,omitempty"`
	// EncryptedTo are the age public keys the archive was encrypted to.
	EncryptedTo []string `json:"encrypted_to,omitempty"`
	// DatabasesLeftOut are the Postgres server's other databases, which the
	// dump does not hold.
	DatabasesLeftOut []string `json:"databases_left_out,omitempty"`
	CreatedAt        string   `json:"created_at"`
}

func toBackupDTO(b db.Backup) backupDTO {
	return backupDTO{
		ID: b.ID, Kind: b.Kind, Destination: b.Destination, Size: b.Size,
		Status: b.Status, Error: b.Error.String,
		DBDump: b.DbDump.String, DBDumpError: b.DbDumpError.String,
		SkippedPaths: backups.DecodeSkipped(b.SkippedPaths),
		Volumes:      backups.DecodeVolumes(b.Volumes),
		Verify:       b.VerifyStatus, VerifyDetail: b.VerifyDetail,
		VerifyTables: nullInt(b.VerifyTables), VerifyRows: nullInt(b.VerifyRows),
		SHA256:      b.Sha256,
		EncryptedTo: backups.SplitKeys(b.EncryptedTo), DatabasesLeftOut: backups.SplitKeys(b.DatabasesLeftOut),
		CreatedAt: b.CreatedAt,
	}
}

func nullInt(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

func (a *API) backupRoutes(r chi.Router) {
	r.Get("/", a.handleListBackups)
	r.Get("/schedule", a.handleGetBackupSchedule)
	// A deploy token may take a backup. It runs no prune itself, but it counts
	// toward the schedule's retention when the next scheduled backup prunes.
	r.With(auth.RequireDeployer).Post("/", a.handleCreateBackup)
	r.Group(func(r chi.Router) {
		r.Use(auth.RequireRole("member"))
		// Restoring writes old files over the live ones, .env included. A
		// person does that in the panel, not a script holding a token.
		r.With(auth.RejectToken).Post("/{id}/restore", a.handleRestoreBackup)
		r.Put("/schedule", a.handleSetBackupSchedule)
	})
}

func (a *API) handleListBackups(w http.ResponseWriter, r *http.Request) {
	list, err := a.Backups.List(r.Context(), chi.URLParam(r, "name"))
	if errors.Is(err, projects.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	if err != nil {
		a.internalError(w, "list backups", err)
		return
	}
	out := make([]backupDTO, 0, len(list))
	for _, b := range list {
		out = append(out, toBackupDTO(b))
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *API) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Destination string `json:"destination"`
		// Verify loads the database dump into a throwaway copy of the
		// database and counts it before the archive is written.
		Verify bool `json:"verify"`
	}
	// An empty body means a local backup. A body that does not parse must
	// not quietly become one when it named another destination.
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}

	name := chi.URLParam(r, "name")
	b, err := a.Backups.Run(r.Context(), name, "manual", req.Destination, req.Verify)
	if errors.Is(err, projects.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	if errors.Is(err, backups.ErrBackupInProgress) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		// The row records the failure; surface both.
		writeJSON(w, http.StatusBadGateway, toBackupDTO(b))
		return
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "backup.create", "project", name, remoteIP(r), nil)
	writeJSON(w, http.StatusCreated, toBackupDTO(b))
}

func (a *API) handleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid backup id")
		return
	}

	var req struct {
		// Volumes are the keys of the backup's volumes to put back too.
		Volumes []string `json:"volumes"`
		// Identity is the age secret key for an encrypted backup. It is
		// used for this request alone: never stored, logged or audited.
		Identity string `json:"identity"`
	}
	// An empty body restores the project's files alone, as before volumes.
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}

	err = a.Backups.Restore(r.Context(), name, id, req.Volumes, req.Identity)
	if errors.Is(err, backups.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "backup not found")
		return
	}
	if errors.Is(err, backups.ErrBadRestore) {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if errors.Is(err, backups.ErrBackupInProgress) || errors.Is(err, deploy.ErrDeployInProgress) ||
		errors.Is(err, deploy.ErrRestoreInProgress) || errors.Is(err, deploy.ErrServicesStarting) ||
		errors.Is(err, deploy.ErrStagingCopying) {
		writeError(w, http.StatusConflict, "conflict", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, "restore_failed", err.Error())
		return
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "backup.restore", "project", name, remoteIP(r),
		map[string]any{"backup": id, "volumes": req.Volumes, "with_key": req.Identity != ""})
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) handleGetBackupSchedule(w http.ResponseWriter, r *http.Request) {
	sched, err := a.Backups.GetSchedule(r.Context(), chi.URLParam(r, "name"))
	if errors.Is(err, projects.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	if err != nil {
		a.internalError(w, "get schedule", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"interval":        sched.Interval,
		"destination":     sched.Destination,
		"retention_count": sched.RetentionCount,
		"enabled":         sched.Enabled != 0,
		"verify":          sched.Verify,
		"skip_volumes":    skipVolumesOut(sched.SkipVolumes),
	})
}

func (a *API) handleSetBackupSchedule(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Interval       string `json:"interval"`
		Destination    string `json:"destination"`
		RetentionCount int64  `json:"retention_count"`
		Enabled        bool   `json:"enabled"`
		// Verify is off, weekly or every; absent leaves it as it is.
		Verify *string `json:"verify"`
		// SkipVolumes are the volume keys every backup leaves out; absent
		// leaves the list as it is.
		SkipVolumes *[]string `json:"skip_volumes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if req.Verify != nil {
		if err := backups.CheckVerify(*req.Verify); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
	}
	if req.SkipVolumes != nil {
		if err := backups.CheckSkipVolumes(*req.SkipVolumes); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
	}
	name := chi.URLParam(r, "name")
	err := a.Backups.SetSchedule(r.Context(), name, req.Interval, req.Destination, req.RetentionCount, req.Enabled, req.Verify, req.SkipVolumes)
	if errors.Is(err, projects.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "project not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "backup.schedule", "project", name, remoteIP(r), req)
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// S3 settings (admin)

func (a *API) handleGetS3Config(w http.ResponseWriter, r *http.Request) {
	cfg, configured := a.Backups.S3ConfigStatus(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"configured": configured, "endpoint": cfg.Endpoint, "region": cfg.Region,
		"bucket": cfg.Bucket, "key_prefix": cfg.KeyPrefix,
	})
}

func (a *API) handleSetS3Config(w http.ResponseWriter, r *http.Request) {
	var cfg backups.S3Config
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if !cfg.Configured() {
		writeError(w, http.StatusBadRequest, "bad_request", "endpoint, bucket, access_key, and secret_key are required")
		return
	}
	if err := a.Backups.SetS3Config(r.Context(), cfg); err != nil {
		a.internalError(w, "set s3 config", err)
		return
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "backup.s3_configure", "", "", remoteIP(r), nil)
	w.WriteHeader(http.StatusNoContent)
}

// backupSettings are the panel-wide backup settings.
type backupSettings struct {
	// VerifyMemoryMB is the memory, in MiB, a throwaway database that
	// checks a dump may use.
	VerifyMemoryMB int `json:"verify_memory_mb"`
}

func (a *API) handleGetBackupSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings": backupSettings{VerifyMemoryMB: a.Backups.VerifyMemoryMB(r.Context())},
		"defaults": backupSettings{VerifyMemoryMB: backups.DefaultVerifyMemoryMB},
		"min":      backupSettings{VerifyMemoryMB: backups.MinVerifyMemoryMB},
		"max":      backupSettings{VerifyMemoryMB: backups.MaxVerifyMemoryMB},
	})
}

func (a *API) handleSetBackupSettings(w http.ResponseWriter, r *http.Request) {
	var req backupSettings
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	if err := a.Backups.SetVerifyMemoryMB(r.Context(), req.VerifyMemoryMB); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "backup.settings", "", "", remoteIP(r), req)
	w.WriteHeader(http.StatusNoContent)
}

// encryptionState is the backup encryption settings: the age public keys
// new backups are encrypted to, none when they are plain.
type encryptionState struct {
	Recipients []string `json:"recipients"`
}

func (a *API) handleGetBackupEncryption(w http.ResponseWriter, r *http.Request) {
	keys, err := a.Backups.EncryptionRecipients(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if keys == nil {
		keys = []string{}
	}
	writeJSON(w, http.StatusOK, encryptionState{Recipients: keys})
}

// handleStartKeyCheck takes one or two age public keys and returns a code
// encrypted to each. Nothing changes until the codes come back.
func (a *API) handleStartKeyCheck(w http.ResponseWriter, r *http.Request) {
	var req encryptionState
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	challenges, err := a.Backups.StartKeyCheck(r.Context(), req.Recipients)
	if errors.Is(err, backups.ErrKeyCheck) {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"challenges": challenges})
}

// handleFinishKeyCheck takes the decrypted codes and, when each matches,
// encrypts new backups to the checked keys.
func (a *API) handleFinishKeyCheck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Codes []string `json:"codes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	keys, err := a.Backups.FinishKeyCheck(r.Context(), req.Codes)
	if errors.Is(err, backups.ErrKeyCheck) {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "backup.encryption", "", "", remoteIP(r), map[string]any{"recipients": keys})
	writeJSON(w, http.StatusOK, encryptionState{Recipients: keys})
}

func (a *API) handleDisableBackupEncryption(w http.ResponseWriter, r *http.Request) {
	if err := a.Backups.DisableEncryption(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	user, _ := auth.UserFrom(r.Context())
	a.Audit.Write(r.Context(), user.ID, "backup.encryption", "", "", remoteIP(r), map[string]any{"recipients": []string{}})
	w.WriteHeader(http.StatusNoContent)
}

// skipVolumesOut is the schedule's skip_volumes as a JSON array, never null.
func skipVolumesOut(raw string) []string {
	if keys := backups.DecodeSkipVolumes(raw); keys != nil {
		return keys
	}
	return []string{}
}
