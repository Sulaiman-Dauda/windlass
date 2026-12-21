// Package backups archives project directories (with best-effort DB dumps
// for template databases), locally or to S3-compatible storage, manually or
// on a simple schedule.
package backups

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/dbdetect"
	"github.com/windlass-dev/windlass/internal/events"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/secrets"
	"github.com/windlass-dev/windlass/internal/store/db"
)

var (
	ErrNotFound         = errors.New("backup not found")
	ErrBackupInProgress = errors.New("a backup or restore is already running for this project")
	// ErrBadRestore is a restore request the backup cannot meet.
	ErrBadRestore = errors.New("invalid restore")
)

const s3SettingKey = "backups.s3"

type Service struct {
	q         *db.Queries
	agent     agent.Agent
	projects  *projects.Service
	box       *secrets.Box
	bus       *events.Bus
	logger    *slog.Logger
	runningMu sync.Mutex
	running   map[string]bool
	deploys   DeployHold
	// keyCheck is the encryption key check waiting for its codes.
	keyMu    sync.Mutex
	keyCheck *keyCheck
	// usedMu makes noteKeys read and write its setting one at a time.
	usedMu sync.Mutex
	// skipped holds the schedules whose run a held lock put off, so the
	// retry every minute logs once. Only the scheduler goroutine uses it.
	skipped map[int64]bool
}

// DeployHold keeps a project's deployments, and starts and restarts of its
// services, from beginning while a restore changes it. The deploy service
// implements it.
type DeployHold interface {
	HoldForRestore(ctx context.Context, project string) (release func(restored bool), err error)
}

// SetDeployHold makes each restore hold the project's deployments. main
// sets it; without it a restore holds nothing back.
func (s *Service) SetDeployHold(h DeployHold) { s.deploys = h }

func New(q *db.Queries, ag agent.Agent, proj *projects.Service, box *secrets.Box, bus *events.Bus, logger *slog.Logger) *Service {
	return &Service{q: q, agent: ag, projects: proj, box: box, bus: bus, logger: logger,
		running: map[string]bool{}}
}

// ---------------------------------------------------------------------------
// S3 settings (stored encrypted in the settings table)

func (s *Service) SetS3Config(ctx context.Context, cfg S3Config) error {
	plain, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	enc, err := s.box.Encrypt(plain)
	if err != nil {
		return err
	}
	wrapped, _ := json.Marshal(map[string]string{"enc": fmt.Sprintf("%x", enc)})
	return s.q.SetSetting(ctx, db.SetSettingParams{Key: s3SettingKey, Value: string(wrapped)})
}

// S3ConfigStatus returns the S3 destination with its keys removed, and
// whether one is configured.
func (s *Service) S3ConfigStatus(ctx context.Context) (S3Config, bool) {
	cfg, err := s.s3Config(ctx)
	if err != nil || !cfg.Configured() {
		return S3Config{}, false
	}
	cfg.AccessKey, cfg.SecretKey = "", ""
	return cfg, true
}

func (s *Service) s3Config(ctx context.Context) (S3Config, error) {
	raw, err := s.q.GetSetting(ctx, s3SettingKey)
	if errors.Is(err, sql.ErrNoRows) {
		return S3Config{}, nil
	}
	if err != nil {
		return S3Config{}, err
	}
	var wrapped map[string]string
	if err := json.Unmarshal([]byte(raw), &wrapped); err != nil {
		return S3Config{}, err
	}
	var enc []byte
	if _, err := fmt.Sscanf(wrapped["enc"], "%x", &enc); err != nil {
		return S3Config{}, err
	}
	plain, err := s.box.Decrypt(enc)
	if err != nil {
		return S3Config{}, err
	}
	var cfg S3Config
	err = json.Unmarshal(plain, &cfg)
	return cfg, err
}

// ---------------------------------------------------------------------------
// Backup / restore

// FailInterrupted marks failed every backup row still pending, which at
// startup can only be one the panel stopped in the middle of, so it counts
// as failed instead of staying pending for good, and raises backup_failed
// when it is the project's latest backup. It changes rows only;
// any partial archive is left where it is. Call it before RunScheduler and
// before the API serves, so no backup of this run is caught.
func (s *Service) FailInterrupted(ctx context.Context) error {
	n, err := s.q.FailInterruptedBackups(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		s.logger.Warn("marked interrupted backups failed", "count", n)
	}
	return nil
}

// Run performs a backup synchronously and records it. verify loads the
// database dump into a throwaway copy of the database and counts it.
func (s *Service) Run(ctx context.Context, projectName, kind, destination string, verify bool) (db.Backup, error) {
	p, err := s.projects.Get(ctx, projectName)
	if err != nil {
		return db.Backup{}, err
	}
	if !s.start(projectName) {
		return db.Backup{}, ErrBackupInProgress
	}
	defer s.done(projectName)
	if destination != "s3" {
		destination = "local"
	}

	rec, err := s.q.CreateBackup(ctx, db.CreateBackupParams{
		ProjectID: p.ID, Kind: kind, Destination: destination,
	})
	if err != nil {
		return db.Backup{}, err
	}

	res, err := s.execute(ctx, p, destination, verify)
	status, errMsg := "done", ""
	if err != nil {
		status, errMsg = "failed", err.Error()
		s.logger.Error("backup failed", "project", projectName, "error", err)
	}
	path, size, dump := res.path, res.size, res.dump
	dbDump := sql.NullString{String: dump.status, Valid: dump.status != ""}
	dbDumpErr := sql.NullString{String: dump.reason, Valid: dump.reason != ""}
	skippedJSON := encodeSkipped(res.skipped)
	volumesJSON := encodeVolumes(res.volumes)
	leftOut := strings.Join(dump.leftOut, "\n")
	ver := res.verify
	verTables := sql.NullInt64{Int64: ver.tables, Valid: ver.status == verifyOK}
	verRows := sql.NullInt64{Int64: ver.rows, Valid: ver.status == verifyOK}
	// Timed from the backup's start, as the schedule is.
	if ver.status == verifyOK || ver.status == verifyBad {
		if err := s.q.SetVerifyAttempt(context.WithoutCancel(ctx), db.SetVerifyAttemptParams{
			VerifyAttemptedAt: rec.CreatedAt, ProjectID: p.ID,
		}); err != nil {
			s.logger.Warn("record the dump check", "project", projectName, "error", err)
		}
	}
	if ferr := s.q.FinishBackup(context.WithoutCancel(ctx), db.FinishBackupParams{
		Status: status, Path: path, Size: size,
		Error:  sql.NullString{String: errMsg, Valid: errMsg != ""},
		DbDump: dbDump, DbDumpError: dbDumpErr, SkippedPaths: skippedJSON,
		Volumes:      volumesJSON,
		VerifyStatus: ver.status, VerifyDetail: ver.detail,
		VerifyTables: verTables, VerifyRows: verRows,
		Sha256:      res.sha256,
		EncryptedTo: res.encryptedTo, DatabasesLeftOut: leftOut,
		ID: rec.ID,
	}); ferr != nil {
		return db.Backup{}, ferr
	}
	s.bus.Publish(events.Event{Topic: "backup", Type: "backup." + status, Resource: projectName})
	if status == "done" {
		s.noteKeys(context.WithoutCancel(ctx), projectName, res.encryptedTo)
	}

	rec.Status = status
	rec.Path = path
	rec.Size = size
	rec.DbDump = dbDump
	rec.DbDumpError = dbDumpErr
	rec.SkippedPaths = skippedJSON
	rec.Volumes = volumesJSON
	rec.VerifyStatus, rec.VerifyDetail = ver.status, ver.detail
	rec.VerifyTables, rec.VerifyRows = verTables, verRows
	rec.Sha256 = res.sha256
	rec.EncryptedTo = res.encryptedTo
	rec.DatabasesLeftOut = leftOut
	if err != nil {
		return rec, err
	}
	return rec, nil
}

func (s *Service) start(project string) bool {
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	if s.running[project] {
		return false
	}
	s.running[project] = true
	return true
}

func (s *Service) done(project string) {
	s.runningMu.Lock()
	delete(s.running, project)
	s.runningMu.Unlock()
}

// runResult is what one backup run made, for its row.
type runResult struct {
	path    string
	size    int64
	dump    dumpResult
	skipped []agent.SkippedPath
	volumes []agent.VolumeResult
	verify  verifyResult
	sha256  string
	// encryptedTo is the age keys the archive was encrypted to, one per
	// line, or empty.
	encryptedTo string
}

func (s *Service) execute(ctx context.Context, p db.Project, destination string, verify bool) (runResult, error) {
	// The dump is spooled to the backups dir and injected into the archive
	// without touching the live project. The archive walk skips the
	// project's own .windlass/backup, where a restore leaves the dump it
	// unpacked, so the archive holds this run's dump or none.
	dump := s.dumpDatabase(ctx, p.Name)
	req := agent.ArchiveReq{ExtraFiles: map[string]string{}}
	if dump.path != "" {
		req.ExtraFiles[dumpArchivePath] = dump.path
		defer func() {
			if err := s.agent.FS().RemoveArchive(context.WithoutCancel(ctx), dump.path); err != nil {
				s.logger.Warn("remove spooled database dump", "path", dump.path, "error", err)
			}
		}()
		// The dump stands for the database's own files, and a copy of a
		// running database's files is not a backup of it.
		req.Skip = s.databaseBinds(ctx, p.Name, dump.service)
	}
	res := runResult{dump: dump}
	// A setting that cannot be read fails the backup rather than writing a
	// plain archive where an encrypted one was asked for.
	recipients, err := s.EncryptionRecipients(ctx)
	if err != nil {
		return res, fmt.Errorf("read the encryption keys: %w", err)
	}
	req.Recipients = recipients
	// Checked before the archive is written, so before it is encrypted.
	if verify {
		res.verify = s.verifyDump(ctx, p.Name, dump)
	}
	var left []agent.VolumeResult
	req.Volumes, left = s.chooseVolumes(ctx, p, dump)
	if err := s.checkRoom(ctx, p.Name, req); err != nil {
		res.volumes = left
		return res, err
	}

	info, err := s.agent.FS().ArchiveProject(ctx, p.Name, req)
	if err != nil {
		res.volumes = left
		return res, fmt.Errorf("archive: %w", err)
	}
	res.skipped = info.Skipped
	res.volumes = mergeVolumes(info.Volumes, left)
	res.sha256 = info.SHA256
	res.encryptedTo = strings.Join(recipients, "\n")

	if destination == "s3" {
		cfg, err := s.s3Config(ctx)
		if err != nil {
			return res, err
		}
		if !cfg.Configured() {
			return res, errors.New("S3 is not configured: an admin sets it in Settings, Backups")
		}
		key := p.Name + "/" + filepath.Base(info.Path)
		if err := newS3(cfg).PutFile(ctx, key, info.Path); err != nil {
			return res, err
		}
		res.path, res.size = key, info.Size
		return res, nil
	}
	res.path, res.size = info.Path, info.Size
	return res, nil
}

// databaseDataDirs are where the database images Windlass dumps keep their
// data. PGDATA, when the service sets it, is added.
var databaseDataDirs = []string{
	"/var/lib/postgresql", // the official image; /data below it before Postgres 18
	"/var/lib/mysql",      // MySQL, MariaDB, Percona
	"/home/postgres/pgdata",
	"/bitnami/postgresql", "/bitnami/mysql", "/bitnami/mariadb",
}

// broadParents are directories above a data dir whose bind holds far more
// than the database; a bind of one of them is archived, not skipped.
var broadParents = []string{"/", "/var", "/var/lib", "/home", "/bitnami"}

// holdsDatabaseData reports whether a mount at target holds the database's
// data directory, or lies inside it.
func holdsDatabaseData(target string, env map[string]string) bool {
	dirs := databaseDataDirs
	if pgdata := env["PGDATA"]; pgdata != "" {
		dirs = append(slices.Clone(dirs), path.Clean(pgdata))
	}
	target = path.Clean(target)
	for _, d := range dirs {
		if target == d || strings.HasPrefix(target, d+"/") ||
			(strings.HasPrefix(d, target+"/") && !slices.Contains(broadParents, target)) {
			return true
		}
	}
	return false
}

// databaseBinds returns the bind mounts of the database service inside the
// project directory that hold its data, as project-relative paths with the
// reason to skip them. Config and init files bound into the container are
// not data the dump covers, so they stay in the archive, and a bind of the
// whole project directory is never skipped.
func (s *Service) databaseBinds(ctx context.Context, project, service string) map[string]string {
	if service == "" {
		return nil
	}
	cfg, err := s.agent.Compose().Config(ctx, project)
	if err != nil {
		s.logger.Warn("backup could not read compose config for database mounts", "project", project, "error", err)
		return nil
	}
	svc, ok := cfg.Services[service]
	if !ok || cfg.WorkingDir == "" {
		return nil
	}
	skip := map[string]string{}
	for _, m := range svc.Mounts {
		if m.Type != "bind" || m.Source == "" || !holdsDatabaseData(m.Target, svc.Environment) {
			continue
		}
		rel, err := filepath.Rel(cfg.WorkingDir, m.Source)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		skip[filepath.ToSlash(rel)] = fmt.Sprintf("data of database service %s; the dump in this backup covers it", service)
	}
	return skip
}

// encodeSkipped is the skipped_paths column value: a JSON array, or empty.
func encodeSkipped(skipped []agent.SkippedPath) string {
	if len(skipped) == 0 {
		return ""
	}
	data, err := json.Marshal(skipped)
	if err != nil {
		return ""
	}
	return string(data)
}

// DecodeSkipped reads the skipped_paths column; anything unreadable is
// treated as nothing skipped.
func DecodeSkipped(raw string) []agent.SkippedPath {
	if raw == "" {
		return nil
	}
	var out []agent.SkippedPath
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

// Restore replaces the project directory with a backup's contents and
// redeploys nothing, the user chooses when to deploy the restored state.
//
// volumes are the keys of the backup's volumes to put back as well. None
// are touched unless named, and each needs the services that use it
// stopped.
//
// identity is the age secret key for an encrypted backup, used for this
// restore and never kept; a plain backup ignores it.
func (s *Service) Restore(ctx context.Context, projectName string, backupID int64, volumes []string, identity string) error {
	b, err := s.q.GetBackup(ctx, db.GetBackupParams{Name: projectName, ID: backupID})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if b.Status != "done" {
		return errors.New("cannot restore an incomplete backup")
	}
	for _, key := range volumes {
		i := slices.IndexFunc(DecodeVolumes(b.Volumes), func(v agent.VolumeResult) bool { return v.Key == key })
		if i < 0 || DecodeVolumes(b.Volumes)[i].Status != agent.VolumeIncluded {
			return fmt.Errorf("%w: this backup does not hold volume %q whole", ErrBadRestore, key)
		}
	}
	// The key is checked against the row first, so a wrong one is refused
	// before a download or a long decrypt.
	encryptedTo := SplitKeys(b.EncryptedTo)
	if len(encryptedTo) > 0 {
		if strings.TrimSpace(identity) == "" {
			return fmt.Errorf("%w: this backup is encrypted; paste the age secret key (AGE-SECRET-KEY-1...) for one of its keys", ErrBadRestore)
		}
		opens, err := identityOpens(identity, encryptedTo)
		if err != nil {
			return fmt.Errorf("%w: %s", ErrBadRestore, err.Error())
		}
		if !opens {
			short := make([]string, len(encryptedTo))
			for i, k := range encryptedTo {
				short[i] = ShortKey(k)
			}
			return fmt.Errorf("%w: that key does not open this backup, which was encrypted to %s", ErrBadRestore, strings.Join(short, " and "))
		}
	}
	// A backup walking the directory while a restore swaps it out would
	// archive half of each, so the two share the per-project lock.
	if !s.start(projectName) {
		return ErrBackupInProgress
	}
	defer s.done(projectName)

	archivePath := b.Path
	if b.Destination == "s3" {
		cfg, err := s.s3Config(ctx)
		if err != nil || !cfg.Configured() {
			return errors.New("S3 is not configured")
		}
		dir, err := s.agent.FS().BackupsDir(ctx)
		if err != nil {
			return err
		}
		// The prefix lets the agent clear it if the panel dies on the way.
		downloaded := filepath.Join(dir, ".windlass-download-"+filepath.Base(b.Path))
		archivePath = downloaded
		if err := newS3(cfg).GetFile(ctx, b.Path, downloaded); err != nil {
			return err
		}
		defer func() {
			if err := s.agent.FS().RemoveArchive(context.WithoutCancel(ctx), downloaded); err != nil {
				s.logger.Warn("remove downloaded backup", "path", downloaded, "error", err)
			}
		}()
	}

	// The archive must be the one the backup wrote: a file damaged on disk
	// or in the bucket is refused before anything in the project moves.
	if b.Sha256 != "" {
		sum, err := s.agent.FS().ArchiveSHA256(ctx, archivePath)
		if err != nil {
			return fmt.Errorf("read the archive to check it: %w", err)
		}
		if sum != b.Sha256 {
			return errors.New("the archive has changed since the backup was made (its SHA-256 differs), so it is damaged or not the same file; nothing was restored")
		}
	}

	// The whole archive is decrypted and authenticated before anything in
	// the project moves, and the plain copy is removed however this ends.
	restoreFrom := archivePath
	if len(encryptedTo) > 0 {
		plain, err := s.agent.FS().DecryptArchive(ctx, archivePath, identity)
		if errors.Is(err, agent.ErrWrongKey) || errors.Is(err, agent.ErrNotAKey) {
			return fmt.Errorf("%w: %s", ErrBadRestore, err.Error())
		}
		if err != nil {
			return fmt.Errorf("decrypt the backup, nothing was restored: %w", err)
		}
		defer func() {
			if err := s.agent.FS().RemoveArchive(context.WithoutCancel(ctx), plain); err != nil {
				s.logger.Error("remove the decrypted backup", "path", plain, "error", err)
			}
		}()
		restoreFrom = plain
	}

	// Taken after the download, so a slow S3 fetch does not hold deploys.
	// A deploy that waited starts only on a project that was restored.
	restored := false
	if s.deploys != nil {
		release, err := s.deploys.HoldForRestore(ctx, projectName)
		if err != nil {
			return fmt.Errorf("restore not started: %w", err)
		}
		defer func() { release(restored) }()
	}
	err = s.agent.FS().RestoreProject(ctx, projectName, restoreFrom, volumes)
	restored = err == nil || errors.Is(err, agent.ErrRestoreLeftover)
	if errors.Is(err, agent.ErrRestoreLeftover) {
		s.logger.Warn("restore left replaced files behind", "project", projectName, "error", err)
	} else if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	s.bus.Publish(events.Event{Topic: "backup", Type: "backup.restored", Resource: projectName})
	return nil
}

func (s *Service) List(ctx context.Context, projectName string) ([]db.Backup, error) {
	if _, err := s.projects.Get(ctx, projectName); err != nil {
		return nil, err
	}
	return s.q.ListProjectBackups(ctx, projectName)
}

// dumpArchivePath is where a backup archive holds the database dump.
const dumpArchivePath = ".windlass/backup/db_dump.sql"

// Values of backups.db_dump.
const (
	dumpIncluded = "included"
	dumpFailed   = "failed"
	dumpNone     = "none"
)

// dumpResult is what dumpDatabase did: its status, the reason a dump was
// not taken, and the spooled dump's path when it was.
type dumpResult struct {
	status, reason, path string
	// service is the compose service the dump was taken from, container
	// its container's ID and engine its database engine.
	service, container, engine string
	// size is the spooled dump's length in bytes.
	size int64
	// leftOut are the server's databases the dump does not hold.
	leftOut []string
}

// dumpDatabase takes a native dump from the project's database container,
// if it has one, and spools it to the backups dir so its size is bounded by
// the disk rather than memory. The container is recognised by its image or
// service name, and the dump command runs with that container's own
// environment, so it finds the credentials whether they were written in
// compose.yaml, .env or another env_file. A failed dump does not fail the
// backup, since the file archive still holds compose and env, but the
// result says why so the record can.
func (s *Service) dumpDatabase(ctx context.Context, project string) dumpResult {
	failed := func(reason string, args ...any) dumpResult {
		reason = clip(reason, maxDumpReason)
		s.logger.Warn("backup has no database dump", append([]any{"project", project, "reason", reason}, args...)...)
		return dumpResult{status: dumpFailed, reason: reason}
	}
	containers, err := s.agent.Docker().ListContainers(ctx, agent.ContainerFilter{ComposeProject: project})
	if err != nil {
		return failed("could not list the project's containers: " + err.Error())
	}
	target, engine := databaseContainer(containers)
	if engine == "" {
		// No container, but the compose file may still name a database: a
		// project that is down, or whose database was removed. Its data is
		// then missing from the backup, which "none" would hide.
		if svc := s.databaseService(ctx, project); svc != "" {
			return failed(fmt.Sprintf("database service %s has no container", svc))
		}
		return dumpResult{status: dumpNone}
	}
	if target.State != "running" {
		return failed(fmt.Sprintf("database container %s is not running", target.Name), "engine", engine)
	}

	dumpCtx, cancel := context.WithTimeout(ctx, dumpTimeout)
	defer cancel()
	sess, err := s.agent.Exec().Start(dumpCtx, agent.ExecReq{
		ContainerID: target.ID,
		Cmd:         []string{"sh", "-c", dbdetect.DumpCommands[engine]},
	})
	if err != nil {
		return failed("could not start the dump: " + err.Error())
	}
	defer sess.Close()

	// The session's output feeds a pipe the spool reads. If the spool stops
	// early, the rest of the output is drained so the session can end.
	pr, pw := io.Pipe()
	go func() {
		for chunk := range sess.Output() {
			_, _ = pw.Write(chunk)
		}
		_ = pw.Close()
	}()
	path, size, spoolErr := s.agent.FS().SpoolFile(dumpCtx, pr)
	_ = pr.CloseWithError(errors.New("spool ended"))
	if spoolErr != nil {
		_ = sess.Close()
	}
	code, waitErr := sess.Wait()
	remove := func() {
		if path == "" {
			return
		}
		if err := s.agent.FS().RemoveArchive(context.WithoutCancel(ctx), path); err != nil {
			s.logger.Warn("remove spooled database dump", "path", path, "error", err)
		}
	}
	switch {
	case ctx.Err() != nil:
		remove()
		return failed("the backup was cancelled during the dump")
	case dumpCtx.Err() != nil:
		remove()
		return failed(fmt.Sprintf("the dump took longer than %s", dumpTimeout))
	case spoolErr != nil:
		remove()
		return failed("could not write the dump to disk: " + spoolErr.Error())
	case waitErr != nil:
		remove()
		return failed("the dump failed: "+waitErr.Error(), "exit", code)
	case code != 0:
		remove()
		return failed(fmt.Sprintf("the dump exited with code %d", code))
	case size == 0:
		remove()
		return failed("the dump produced no output")
	}
	return dumpResult{status: dumpIncluded, path: path, size: size, service: target.ComposeService, container: target.ID, engine: engine,
		leftOut: s.otherDatabases(ctx, project, target.ID, engine)}
}

// otherDatabasesTimeout bounds the listing, which reads only the catalog.
const otherDatabasesTimeout = 30 * time.Second

// otherDatabases names the databases the engine's dump leaves out. Failing to
// list them is logged and never fails the backup; what was listed is kept.
func (s *Service) otherDatabases(ctx context.Context, project, container, engine string) []string {
	command := dbdetect.OtherDatabasesCommands[engine]
	if command == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, otherDatabasesTimeout)
	defer cancel()
	out, err := s.runCommand(ctx, container, command, nil)
	if err != nil {
		reason := errorLine(err)
		if ctx.Err() != nil {
			reason = "it was stopped or took over " + otherDatabasesTimeout.String()
		}
		s.logger.Warn("could not list every database the dump leaves out", "project", project, "error", reason)
	}
	names := SplitKeys(out)
	if len(names) > 0 {
		s.logger.Warn("the database dump leaves other databases out", "project", project, "databases", names)
	}
	return names
}

// maxDumpReason caps the stored reason; the stderr tail a failed dump
// returns can run to 4 KiB.
const maxDumpReason = 1000

// clip shortens s to at most n bytes without splitting a character.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// dumpTimeout bounds one database dump.
const dumpTimeout = 10 * time.Minute

// databaseService returns the compose service that looks like a database,
// by the same rules as the container match, or "" when there is none or the
// compose file cannot be read.
func (s *Service) databaseService(ctx context.Context, project string) string {
	cfg, err := s.agent.Compose().Config(ctx, project)
	if err != nil {
		s.logger.Warn("backup could not read compose config", "project", project, "error", err)
		return ""
	}
	var services []agent.Container
	for name, svc := range cfg.Services {
		services = append(services, agent.Container{ComposeService: name, Image: svc.Image})
	}
	best, engine := dbdetect.Best(services)
	if engine == "" {
		return ""
	}
	return best.ComposeService
}

// databaseContainer returns the project's database container and its engine.
func databaseContainer(containers []agent.Container) (agent.Container, string) {
	return dbdetect.Best(containers)
}

// ---------------------------------------------------------------------------
// Schedules

var intervalDurations = map[string]time.Duration{
	"hourly": time.Hour,
	"daily":  24 * time.Hour,
	"weekly": 7 * 24 * time.Hour,
}

// SetSchedule sets the project's schedule and, when skip is not nil, the
// volume keys its backups leave out, in one write. A nil verify keeps how
// often the dump is verified as it was.
func (s *Service) SetSchedule(ctx context.Context, projectName, interval, destination string, retention int64, enabled bool, verify *string, skip *[]string) error {
	p, err := s.projects.Get(ctx, projectName)
	if err != nil {
		return err
	}
	ver := VerifyOff
	if verify != nil {
		if err := CheckVerify(*verify); err != nil {
			return err
		}
		ver = *verify
	} else if cur, err := s.q.GetBackupSchedule(ctx, p.ID); err == nil {
		ver = cur.Verify
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, ok := intervalDurations[interval]; !ok {
		return fmt.Errorf("interval must be hourly, daily, or weekly")
	}
	if destination != "s3" {
		destination = "local"
	}
	if retention <= 0 {
		retention = 7
	}
	en := int64(0)
	if enabled {
		en = 1
	}
	if skip == nil {
		return s.q.UpsertBackupSchedule(ctx, db.UpsertBackupScheduleParams{
			ProjectID: p.ID, Interval: interval, Destination: destination,
			RetentionCount: retention, Enabled: en, Verify: ver,
		})
	}
	raw, err := encodeSkipVolumes(*skip)
	if err != nil {
		return err
	}
	return s.q.UpsertBackupScheduleWithSkipVolumes(ctx, db.UpsertBackupScheduleWithSkipVolumesParams{
		ProjectID: p.ID, Interval: interval, Destination: destination,
		RetentionCount: retention, Enabled: en, Verify: ver, SkipVolumes: raw,
	})
}

func (s *Service) GetSchedule(ctx context.Context, projectName string) (db.BackupSchedule, error) {
	p, err := s.projects.Get(ctx, projectName)
	if err != nil {
		return db.BackupSchedule{}, err
	}
	sched, err := s.q.GetBackupSchedule(ctx, p.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return db.BackupSchedule{ProjectID: p.ID, Interval: "daily", Destination: "local", RetentionCount: 7, Verify: VerifyOff}, nil
	}
	return sched, err
}

// runTimeout ends a scheduled backup that has not finished, so one stuck
// copy cannot hold the project's lock for good. It is under the age at which
// the agent deletes a backup's temp files as a crash's leftovers.
const runTimeout = 4 * time.Hour

// RunScheduler checks due schedules once a minute until ctx ends.
func (s *Service) RunScheduler(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

// tickNow is the scheduler's clock; tests move it.
var tickNow = time.Now

func (s *Service) tick(ctx context.Context) {
	due, err := s.q.ListDueSchedules(ctx)
	if err != nil {
		s.logger.Error("list schedules", "error", err)
		return
	}
	now := tickNow().UTC()
	for _, sched := range due {
		every := intervalDurations[sched.Interval]
		if sched.LastRunAt.Valid {
			last, err := time.Parse(time.RFC3339, sched.LastRunAt.String)
			if err == nil && now.Sub(last) < every {
				continue
			}
		}
		// Without the touch the schedule stays due and would run every tick.
		if err := s.q.TouchScheduleRun(ctx, sched.ID); err != nil {
			s.logger.Error("record schedule run", "project", sched.ProjectName, "error", err)
			continue
		}
		// The clock is read again: an earlier project's backup in this tick
		// can take hours, and the attempt it is compared with is the real
		// start.
		runCtx, cancel := context.WithTimeout(ctx, runTimeout)
		_, err := s.Run(runCtx, sched.ProjectName, "scheduled", sched.Destination, verifyDue(sched.Verify, sched.VerifyAttemptedAt, tickNow().UTC()))
		cancel()
		// A failed backup is logged by Run; a held lock is not. The run never
		// started, so the schedule's last run goes back to what it was and
		// the next tick tries again, rather than losing the interval.
		if errors.Is(err, ErrBackupInProgress) {
			if !s.skipped[sched.ID] {
				s.logger.Warn("scheduled backup put off until the lock is free", "project", sched.ProjectName, "error", err)
				if s.skipped == nil {
					s.skipped = map[int64]bool{}
				}
				s.skipped[sched.ID] = true
			}
			if err := s.q.SetScheduleRun(ctx, db.SetScheduleRunParams{ID: sched.ID, LastRunAt: sched.LastRunAt}); err != nil {
				s.logger.Error("restore schedule run", "project", sched.ProjectName, "error", err)
			}
			continue
		}
		delete(s.skipped, sched.ID)
		// Prune counts only finished backups, and keeps the last whole copy
		// of a volume that keeps failing, so a failed run deletes nothing
		// good; it still runs, as a full disk is a common cause.
		s.prune(ctx, sched.ProjectID, sched.Destination, sched.RetentionCount)
	}
}

// verifyWeek is how long a weekly schedule waits after a dump was checked.
// It is an hour short of a week, so a weekly or daily schedule whose run
// starts a little early on the clock still checks every seventh day.
const verifyWeek = 7*24*time.Hour - time.Hour

// verifyDue reports whether a scheduled run should check its dump: every
// run, or weekly once a week has passed since the last check that ran,
// whether it passed or not. A check that could not run does not count, so
// the next run tries again. attempted is that check's backup's start.
func verifyDue(verify, attempted string, now time.Time) bool {
	switch verify {
	case VerifyEvery:
		return true
	case VerifyWeekly:
	default:
		return false
	}
	if attempted == "" {
		return true
	}
	at, err := time.Parse(time.RFC3339, attempted)
	return err != nil || now.Sub(at) >= verifyWeek
}

// prune keeps the newest N completed backups for one destination. Data is
// deleted before its record so a transient storage failure remains retryable.
// pruneable is the rows, newest first, that retention deletes: all but the
// newest keep, except that a volume every kept backup failed to copy keeps
// its newest whole copy. A volume that fails on every run would otherwise
// leave no copy once its last good backup aged out.
func pruneable(rows []db.Backup, keep int64) []db.Backup {
	if int64(len(rows)) <= keep {
		return nil
	}
	failed, whole := map[string]bool{}, map[string]bool{}
	// A failure with no key, such as a compose file that could not be read,
	// may have missed any volume, so it holds a whole copy of each.
	anyFailed := false
	for _, r := range rows[:keep] {
		for _, v := range DecodeVolumes(r.Volumes) {
			switch v.Status {
			case agent.VolumeFailed:
				failed[v.Key] = true
				anyFailed = anyFailed || v.Key == ""
			case agent.VolumeIncluded:
				whole[v.Key] = true
			}
		}
	}
	var out []db.Backup
	for _, r := range rows[keep:] {
		held := false
		for _, v := range DecodeVolumes(r.Volumes) {
			if v.Status == agent.VolumeIncluded && (failed[v.Key] || anyFailed) && !whole[v.Key] {
				whole[v.Key], held = true, true
			}
		}
		if !held {
			out = append(out, r)
		}
	}
	return out
}

func (s *Service) prune(ctx context.Context, projectID int64, destination string, keep int64) {
	rows, err := s.q.ListBackupsForPrune(ctx, db.ListBackupsForPruneParams{
		ProjectID: projectID, Destination: destination,
	})
	if err != nil || int64(len(rows)) <= keep {
		return
	}
	var remote *s3Client
	if destination == "s3" {
		cfg, err := s.s3Config(ctx)
		if err != nil || !cfg.Configured() {
			s.logger.Warn("prune S3 backups", "error", err)
			return
		}
		remote = newS3(cfg)
	}
	for _, old := range pruneable(rows, keep) {
		if remote != nil {
			if err := remote.DeleteObject(ctx, old.Path); err != nil {
				s.logger.Warn("prune S3 object", "path", old.Path, "error", err)
				continue
			}
		} else if err := s.agent.FS().RemoveArchive(ctx, old.Path); err != nil {
			s.logger.Warn("prune archive", "path", old.Path, "error", err)
			continue
		}
		if err := s.q.DeleteBackup(ctx, old.ID); err != nil {
			s.logger.Warn("prune backup record", "backup", old.ID, "error", err)
		}
	}
}
