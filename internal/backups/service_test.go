package backups

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/agent/fake"
	"github.com/windlass-dev/windlass/internal/dbdetect"
	"github.com/windlass-dev/windlass/internal/events"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/secrets"
	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/migrations"
)

func TestDatabaseContainerPrefersARunningExactMatch(t *testing.T) {
	containers := []agent.Container{
		{ID: "web", ComposeService: "web", Image: "example/web:latest", State: "running"},
		{ID: "exporter", ComposeService: "metrics", Image: "prometheuscommunity/postgres-exporter", State: "running"},
		{ID: "stopped-db", ComposeService: "postgres", Image: "postgres:17", State: "exited"},
		{ID: "pg", ComposeService: "database", Image: "docker.io/library/postgres:17-alpine", State: "running"},
	}
	if got, engine := databaseContainer(containers); got.ID != "pg" || engine != "postgres" {
		t.Fatalf("target = %q (%s), want pg (postgres)", got.ID, engine)
	}
	if got, _ := databaseContainer(containers[:3]); got.ID != "exporter" {
		t.Fatalf("with only a loose match running, target = %q, want exporter so the attempt is logged", got.ID)
	}
	if got, engine := databaseContainer([]agent.Container{containers[0], containers[2]}); got.ID != "stopped-db" || engine != "postgres" {
		t.Fatalf("with no running database, target = %q (%s), want stopped-db so the skip is logged", got.ID, engine)
	}
	if _, engine := databaseContainer(containers[:1]); engine != "" {
		t.Fatalf("a non-database container was taken for a %s database", engine)
	}
}

func TestDatabaseEngine(t *testing.T) {
	for _, tt := range []struct {
		service, image, want string
		exact                bool
	}{
		{"db", "postgres:18-alpine", "postgres", true},
		{"db", "postgis/postgis:16-3.4", "postgres", true},
		{"db", "pgvector/pgvector:pg17", "postgres", true},
		{"db", "postgres@sha256:abc", "postgres", true},
		{"db", "localhost:5000/postgres:17", "postgres", true},
		{"postgres", "registry.example.com/team/custom-pg:1", "postgres", true},
		{"db", "mysql:8.4", "mysql", true},
		{"db", "mariadb:11", "mysql", true},
		{"MariaDB", "example/db:1", "mysql", true},
		{"db", "container-registry.oracle.com/mysql/community-server:8.4", "mysql", false},
		{"db", "bitnami/postgresql-repmgr:16", "postgres", false},
		{"db", "yobasystems/alpine-mariadb", "mysql", false},
		{"db", "ghcr.io/acme/app-postgres:2", "postgres", false},
		{"metrics", "prometheuscommunity/postgres-exporter", "postgres", false},
		{"web", "ghost:5-alpine", "", false},
		{"cache", "redis:7", "", false},
	} {
		got, exact := dbdetect.Engine(tt.service, tt.image)
		if got != tt.want || exact != tt.exact {
			t.Errorf("Engine(%s, %s) = %q exact=%v, want %q exact=%v", tt.service, tt.image, got, exact, tt.want, tt.exact)
		}
	}
}

func TestBackupRunLockIsPerProject(t *testing.T) {
	s := &Service{running: map[string]bool{}}
	if !s.start("alpha") {
		t.Fatal("first alpha backup was rejected")
	}
	if s.start("alpha") {
		t.Fatal("overlapping alpha backup was accepted")
	}
	if !s.start("bravo") {
		t.Fatal("independent project backup was rejected")
	}
	s.done("alpha")
	if !s.start("alpha") {
		t.Fatal("alpha remained locked after completion")
	}
}

func TestPruneKeepsDestinationSeparateAndRecordOnDeleteFailure(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		t.Fatal(err)
	}
	q := db.New(sqlDB)
	project, err := q.CreateProject(ctx, db.CreateProjectParams{Name: "shop", Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	for i, destination := range []string{"local", "local", "local", "s3"} {
		record, err := q.CreateBackup(ctx, db.CreateBackupParams{
			ProjectID: project.ID, Kind: "manual", Destination: destination,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := q.FinishBackup(ctx, db.FinishBackupParams{
			ID: record.ID, Status: "done", Path: destination + "-" + string(rune('a'+i)),
			Error: sql.NullString{},
		}); err != nil {
			t.Fatal(err)
		}
	}

	ag := fake.New()
	svc := &Service{q: q, agent: ag, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ag.Fail["fs.rmarchive"] = errors.New("storage unavailable")
	svc.prune(ctx, project.ID, "local", 1)
	rows, err := q.ListProjectBackups(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("records after failed delete = %d, want 4", len(rows))
	}

	delete(ag.Fail, "fs.rmarchive")
	svc.prune(ctx, project.ID, "local", 1)
	rows, err = q.ListProjectBackups(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Destination != "s3" || rows[1].Destination != "local" {
		t.Fatalf("prune crossed destinations or kept wrong records: %+v", rows)
	}
}

// newRunEnv wires a backup service to the fake agent with one project, "shop".
func newRunEnv(t *testing.T) (*Service, *fake.Fake, *db.Queries) {
	t.Helper()
	sqlDB, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		t.Fatal(err)
	}
	q := db.New(sqlDB)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	box, _ := secrets.New(bytes.Repeat([]byte{1}, 32))
	ag := fake.New()
	bus := events.NewBus()
	proj := projects.New(q, ag, box, bus, logger)
	if _, err := proj.Create(context.Background(), projects.CreateReq{Name: "shop"}); err != nil {
		t.Fatal(err)
	}
	return New(q, ag, proj, box, bus, logger), ag, q
}

func TestBackupRecordsWhatHappenedToTheDatabaseDump(t *testing.T) {
	web := agent.Container{ID: "web", Name: "shop-web-1", ComposeProject: "shop", ComposeService: "web", Image: "nginx", State: "running"}
	pg := agent.Container{ID: "pg", Name: "shop-db-1", ComposeProject: "shop", ComposeService: "db", Image: "postgres:17", State: "running"}
	stopped := pg
	stopped.State = "exited"

	for _, tt := range []struct {
		name       string
		containers []agent.Container
		script     *fake.ExecScript
		want       string
		reason     string
		inArchive  bool
	}{
		{"no database", []agent.Container{web}, nil, dumpNone, "", false},
		{"database service has no container", []agent.Container{web}, nil, dumpFailed, "database service db has no container", false},
		{"database stopped", []agent.Container{web, stopped}, nil, dumpFailed, "database container shop-db-1 is not running", false},
		{"dump fails", []agent.Container{web, pg}, &fake.ExecScript{Output: "partial", Exit: 1}, dumpFailed, "the dump failed: exit 1", false},
		{"dump empty", []agent.Container{web, pg}, &fake.ExecScript{}, dumpFailed, "the dump produced no output", false},
		{"dump taken", []agent.Container{web, pg}, &fake.ExecScript{Output: "CREATE TABLE marker;"}, dumpIncluded, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, ag, q := newRunEnv(t)
			ag.Containers = tt.containers
			if tt.name == "database service has no container" {
				ag.Resolved["shop"] = agent.ResolvedConfig{Services: map[string]agent.ResolvedService{
					"web": {Image: "nginx"}, "db": {Image: "postgres:17"},
				}}
			}
			if tt.script != nil {
				ag.ExecScripts["pg"] = *tt.script
			}
			rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
			if err != nil {
				t.Fatalf("backup failed: %v", err)
			}
			rows, err := q.ListProjectBackups(context.Background(), "shop")
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows = %d, %v", len(rows), err)
			}
			for _, got := range []db.Backup{rec, rows[0]} {
				if got.Status != "done" || got.DbDump.String != tt.want || got.DbDumpError.String != tt.reason {
					t.Fatalf("record = status %q, db_dump %q, reason %q; want done, %q, %q",
						got.Status, got.DbDump.String, got.DbDumpError.String, tt.want, tt.reason)
				}
			}
			dump, ok := ag.Archives[rec.Path][dumpArchivePath]
			if ok != tt.inArchive || (ok && string(dump) != tt.script.Output) {
				t.Fatalf("archive dump = %q (present %v), want present %v", dump, ok, tt.inArchive)
			}
			if len(ag.Spools) != 0 {
				t.Fatalf("spooled dump left behind: %v", ag.Spools)
			}
		})
	}
}

func TestHoldsDatabaseData(t *testing.T) {
	for target, want := range map[string]bool{
		"/var/lib/postgresql/data":             true,
		"/var/lib/postgresql":                  true,
		"/var/lib/mysql":                       true,
		"/var/lib":                             false, // far more than the database
		"/home":                                false,
		"/home/postgres":                       true,
		"/srv/pg":                              true, // PGDATA below
		"/etc/mysql/conf.d/my.cnf":             false,
		"/docker-entrypoint-initdb.d/init.sql": false,
		"/var/lib/postgresql-backups":          false,
	} {
		if got := holdsDatabaseData(target, map[string]string{"PGDATA": "/srv/pg/data"}); got != want {
			t.Errorf("holdsDatabaseData(%q) = %v, want %v", target, got, want)
		}
	}
}

// With the dump in the archive, the database's bind mounts inside the
// project are left out, recorded on the row and kept by a restore. Binds
// outside the project, or of the whole project, are not touched.
func TestBackupLeavesOutDatabaseFilesItDumped(t *testing.T) {
	pg := agent.Container{ID: "pg", Name: "shop-db-1", ComposeProject: "shop", ComposeService: "db", Image: "postgres:17", State: "running"}
	for _, tt := range []struct {
		name   string
		script fake.ExecScript
		want   string
	}{
		{"dump taken", fake.ExecScript{Output: "CREATE TABLE marker;"}, "data/pg"},
		{"dump failed", fake.ExecScript{Exit: 1}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			s, ag, q := newRunEnv(t)
			ag.Containers = []agent.Container{pg}
			ag.ExecScripts["pg"] = tt.script
			ag.Resolved["shop"] = agent.ResolvedConfig{WorkingDir: "/srv/projects/shop", Services: map[string]agent.ResolvedService{
				"db": {Image: "postgres:17", Mounts: []agent.Mount{
					{Type: "bind", Source: "/srv/projects/shop/data/pg", Target: "/var/lib/postgresql/data"},
					{Type: "bind", Source: "/srv/projects/shop", Target: "/app"},
					{Type: "bind", Source: "/srv/projects/shop/init.sql", Target: "/docker-entrypoint-initdb.d/init.sql"},
					{Type: "bind", Source: "/etc/ssl", Target: "/etc/ssl"},
					{Type: "volume", Source: "shop_cache", Target: "/cache"},
				}},
			}}
			ag.Files["shop"]["data/pg/PG_VERSION"] = []byte("17\n")
			ag.Files["shop"]["init.sql"] = []byte("CREATE TABLE t;")
			rec, err := s.Run(ctx, "shop", "manual", "local", false)
			if err != nil {
				t.Fatal(err)
			}
			got := DecodeSkipped(rec.SkippedPaths)
			_, archived := ag.Archives[rec.Path]["data/pg/PG_VERSION"]
			if tt.want == "" {
				if len(got) != 0 || !archived {
					t.Fatalf("skipped %+v, archived %v; want nothing skipped", got, archived)
				}
				return
			}
			if len(got) != 1 || got[0].Path != tt.want || got[0].Kind != agent.SkipRequested || archived {
				t.Fatalf("skipped %+v, archived %v; want only %s, requested", got, archived, tt.want)
			}
			if _, ok := ag.Archives[rec.Path]["init.sql"]; !ok {
				t.Fatal("an init file bound into the database was left out; the dump does not cover it")
			}
			rows, err := q.ListProjectBackups(ctx, "shop")
			if err != nil || len(rows) != 1 || rows[0].SkippedPaths != rec.SkippedPaths {
				t.Fatalf("stored skipped_paths = %v, %v", rows, err)
			}

			ag.Files["shop"]["data/pg/PG_VERSION"] = []byte("18\n")
			ag.Files["shop"]["added.txt"] = []byte("new")
			if err := s.Restore(ctx, "shop", rec.ID, nil, ""); err != nil {
				t.Fatal(err)
			}
			if string(ag.Files["shop"]["data/pg/PG_VERSION"]) != "18\n" {
				t.Fatalf("restore replaced the skipped database files: %q", ag.Files["shop"]["data/pg/PG_VERSION"])
			}
			if _, ok := ag.Files["shop"]["added.txt"]; ok {
				t.Fatal("restore kept a file the backup held no record of")
			}
		})
	}
}

// A backup taken before migration 0012 has no db_dump, which the API must
// show as unknown rather than as "no database".
func TestOlderBackupHasNoDumpRecord(t *testing.T) {
	s, _, q := newRunEnv(t)
	p, err := s.projects.Get(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := q.CreateBackup(context.Background(), db.CreateBackupParams{ProjectID: p.ID, Kind: "manual", Destination: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if rec.DbDump.Valid || rec.DbDumpError.Valid {
		t.Fatalf("new row has a dump record before it finished: %+v", rec)
	}
}

// A restore swaps the project directory out, so it must not run beside a
// backup walking it, and a leftover from the swap is not a failed restore.
func TestRestoreTakesTheProjectLock(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		t.Fatal(err)
	}
	q := db.New(sqlDB)
	project, err := q.CreateProject(ctx, db.CreateProjectParams{Name: "shop", Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := q.CreateBackup(ctx, db.CreateBackupParams{ProjectID: project.ID, Kind: "manual", Destination: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.FinishBackup(ctx, db.FinishBackupParams{ID: rec.ID, Status: "done", Path: "/backups/shop.tar.gz"}); err != nil {
		t.Fatal(err)
	}
	ag := fake.New()
	ag.Archives["/backups/shop.tar.gz"] = map[string][]byte{"compose.yaml": []byte("services: {}\n")}
	svc := &Service{q: q, agent: ag, bus: events.NewBus(), running: map[string]bool{},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	svc.start("shop")
	if err := svc.Restore(ctx, "shop", rec.ID, nil, ""); !errors.Is(err, ErrBackupInProgress) {
		t.Fatalf("restore during a backup = %v, want ErrBackupInProgress", err)
	}
	for _, call := range ag.Calls {
		if call == "fs.restore(shop)" {
			t.Fatal("restore touched the project while the lock was held")
		}
	}
	svc.done("shop")

	ag.Fail["fs.restore"] = fmt.Errorf("%w: /projects/.windlass-replaced-1: permission denied", agent.ErrRestoreLeftover)
	if err := svc.Restore(ctx, "shop", rec.ID, nil, ""); err != nil {
		t.Fatalf("restore with a leftover = %v, want success", err)
	}
	if !svc.start("shop") {
		t.Fatal("restore did not release the lock")
	}
}

type fakeHold struct {
	err      error
	held     bool
	released func(restored bool)
}

func (h *fakeHold) HoldForRestore(context.Context, string) (func(bool), error) {
	if h.err != nil {
		return nil, h.err
	}
	h.held = true
	return h.released, nil
}

// A restore changes nothing while the project is deploying, and holds
// deploys back until the project is restored.
func TestRestoreHoldsDeploys(t *testing.T) {
	ctx := context.Background()
	sqlDB, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		t.Fatal(err)
	}
	q := db.New(sqlDB)
	project, err := q.CreateProject(ctx, db.CreateProjectParams{Name: "shop", Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := q.CreateBackup(ctx, db.CreateBackupParams{ProjectID: project.ID, Kind: "manual", Destination: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.FinishBackup(ctx, db.FinishBackupParams{ID: rec.ID, Status: "done", Path: "/backups/shop.tar.gz"}); err != nil {
		t.Fatal(err)
	}
	ag := fake.New()
	ag.Archives["/backups/shop.tar.gz"] = map[string][]byte{"compose.yaml": []byte("services: {}\n")}
	svc := &Service{q: q, agent: ag, bus: events.NewBus(), running: map[string]bool{},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	restored := func() bool { return slices.Contains(ag.Calls, "fs.restore(shop)") }

	busy := errors.New("a deployment is already running for this project")
	svc.SetDeployHold(&fakeHold{err: busy})
	if err := svc.Restore(ctx, "shop", rec.ID, nil, ""); !errors.Is(err, busy) {
		t.Fatalf("restore during a deploy = %v, want the hold's reason", err)
	}
	if restored() {
		t.Fatal("restore touched the project while it was deploying")
	}
	if !svc.start("shop") {
		t.Fatal("a refused restore kept the backup lock")
	}
	svc.done("shop")

	releasedAfterRestore := false
	h := &fakeHold{}
	h.released = func(ok bool) { releasedAfterRestore = restored() && ok }
	svc.SetDeployHold(h)
	if err := svc.Restore(ctx, "shop", rec.ID, nil, ""); err != nil {
		t.Fatal(err)
	}
	if !h.held || !releasedAfterRestore {
		t.Fatalf("held = %v, released after the restore = %v", h.held, releasedAfterRestore)
	}

	// A restore that fails releases the hold as not restored.
	var gotOK *bool
	h = &fakeHold{released: func(ok bool) { gotOK = &ok }}
	svc.SetDeployHold(h)
	ag.Fail["fs.restore"] = errors.New("disk full")
	if err := svc.Restore(ctx, "shop", rec.ID, nil, ""); err == nil {
		t.Fatal("restore with the agent failing = nil")
	}
	if gotOK == nil || *gotOK {
		t.Fatalf("released as restored = %v, want false", gotOK)
	}
}

// A backup row left pending by a panel that stopped mid-backup is marked
// failed at startup, so backup_failed goes out. Finished rows and their
// files are left alone.
func TestFailInterruptedMarksPendingBackupsFailed(t *testing.T) {
	ctx := context.Background()
	s, ag, q := newRunEnv(t)
	p, err := q.GetProjectByName(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	done, err := q.CreateBackup(ctx, db.CreateBackupParams{ProjectID: p.ID, Kind: "manual", Destination: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.FinishBackup(ctx, db.FinishBackupParams{ID: done.ID, Status: "done", Path: "/backups/shop.tar.gz"}); err != nil {
		t.Fatal(err)
	}
	pending, err := q.CreateBackup(ctx, db.CreateBackupParams{ProjectID: p.ID, Kind: "scheduled", Destination: "local"})
	if err != nil {
		t.Fatal(err)
	}
	ag.Calls = nil

	if err := s.FailInterrupted(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := q.GetBackup(ctx, db.GetBackupParams{Name: "shop", ID: pending.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "failed" || got.Error.String != "the panel stopped during the backup" || !got.FinishedAt.Valid {
		t.Errorf("pending row = %s %q finished %v, want failed with the reason", got.Status, got.Error.String, got.FinishedAt)
	}
	kept, err := q.GetBackup(ctx, db.GetBackupParams{Name: "shop", ID: done.ID})
	if err != nil {
		t.Fatal(err)
	}
	if kept.Status != "done" || kept.Error.Valid || kept.Path != "/backups/shop.tar.gz" {
		t.Errorf("done row = %+v, want it untouched", kept)
	}
	if len(ag.Calls) != 0 {
		t.Errorf("agent calls = %v, want none: only rows change", ag.Calls)
	}
	problems, err := q.ListLatestBackupProblems(ctx)
	if err != nil || len(problems) != 1 || problems[0].ID != pending.ID {
		t.Errorf("backup problems = %+v, %v, want the interrupted backup", problems, err)
	}
}

// A restore's download carries the prefix the agent clears at startup. The
// fake's backups dir does not exist, so the refusal names the file.
func TestRestoreDownloadIsNamedForTheSweep(t *testing.T) {
	ctx := context.Background()
	s, _, q := newRunEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("archive"))
	}))
	defer server.Close()
	if err := s.SetS3Config(ctx, S3Config{Endpoint: server.URL, Region: "test", Bucket: "b", AccessKey: "a", SecretKey: "s"}); err != nil {
		t.Fatal(err)
	}
	project, err := q.GetProjectByName(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	record, err := q.CreateBackup(ctx, db.CreateBackupParams{ProjectID: project.ID, Kind: "manual", Destination: "s3"})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.FinishBackup(ctx, db.FinishBackupParams{ID: record.ID, Status: "done", Path: "shop/shop-1.tar.gz"}); err != nil {
		t.Fatal(err)
	}
	err = s.Restore(ctx, "shop", record.ID, nil, "")
	if err == nil || !strings.Contains(err.Error(), "/.windlass-download-shop-1.tar.gz") {
		t.Fatalf("restore = %v, want a refusal naming a .windlass-download- file", err)
	}
}
