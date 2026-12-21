package backups

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/agent/fake"
	"github.com/windlass-dev/windlass/internal/store/db"
)

const goodDump = "CREATE TABLE public.users (id int);\nCOPY public.users FROM stdin;\n1\n\\.\n\n--\n-- PostgreSQL database dump complete\n--\n\n"

// verifyEnv is a project with one postgres container whose catalog lists
// users and orders. load and counts script the throwaway copy.
type verifyEnv struct {
	dump, tables string
	load         fake.ExecScript
	counts       string
	readyExit    int
	// others is the listing of the server's other databases.
	others fake.ExecScript
	// goneAfterLoad makes the throwaway stop answering once a load ran.
	goneAfterLoad, loaded bool
	// onLoad runs as the load starts.
	onLoad func()
}

func newVerifyEnv() *verifyEnv {
	return &verifyEnv{
		dump:   goodDump,
		tables: "public.orders\npublic.users\n",
		counts: "public.orders\t5\npublic.users\t1200\n",
	}
}

func (e *verifyEnv) install(ag *fake.Fake) {
	pg := agent.Container{ID: "pg", Name: "shop-db-1", ComposeProject: "shop", ComposeService: "db", Image: "postgres:17", State: "running"}
	ag.Containers = []agent.Container{pg}
	ag.Metrics = agent.HostMetrics{MemoryTotal: 8 << 30, MemoryUsed: 2 << 30}
	ag.ExecFunc = func(id string, cmd []string) (fake.ExecScript, bool) {
		line := strings.Join(cmd, " ")
		switch {
		case id == "pg" && strings.Contains(line, "pg_database"):
			return e.others, true
		case id == "pg" && strings.Contains(line, "pg_class") && !strings.Contains(line, "count"):
			return fake.ExecScript{Output: e.tables}, true
		case id == "pg" && strings.Contains(line, "pg_dump"):
			return fake.ExecScript{Output: e.dump}, true
		case strings.HasPrefix(id, "scratch-") && strings.Contains(line, "pg_isready"):
			if e.goneAfterLoad && e.loaded {
				return fake.ExecScript{Exit: 2}, true
			}
			return fake.ExecScript{Exit: e.readyExit}, true
		case strings.HasPrefix(id, "scratch-") && strings.Contains(line, "ON_ERROR_STOP") && strings.Contains(line, "count"):
			return fake.ExecScript{Output: e.counts}, true
		case strings.HasPrefix(id, "scratch-") && strings.Contains(line, "ON_ERROR_STOP"):
			e.loaded = true
			if e.onLoad != nil {
				e.onLoad()
			}
			return e.load, true
		}
		return fake.ExecScript{}, false
	}
}

func TestVerifyDump(t *testing.T) {
	tests := []struct {
		name       string
		edit       func(e *verifyEnv, ag *fake.Fake)
		status     string
		detail     string
		noScratch  bool
		wantTables int64
	}{
		{name: "verified", status: verifyOK, detail: "2 tables, 1,205 rows", wantTables: 2},
		{
			name: "load error keeps the ERROR line only",
			edit: func(e *verifyEnv, _ *fake.Fake) {
				e.load = fake.ExecScript{Exit: 3, Stderr: "psql:<stdin>:12: ERROR:  relation \"x\" does not exist\nLINE 1: INSERT INTO x VALUES ('secret');"}
			},
			status: verifyBad, detail: `the dump did not load into a fresh database: ERROR:  relation "…" does not exist`,
		},
		{
			name: "a value quoted in the ERROR line is blanked",
			edit: func(e *verifyEnv, _ *fake.Fake) {
				e.load = fake.ExecScript{Exit: 1, Stderr: "mysql: [Warning] Using a password on the command line interface can be insecure.\n" +
					"ERROR 1062 (23000) at line 5: Duplicate entry 'secret@x.com' for key 'users.email'"}
			},
			status: verifyBad, detail: "ERROR 1062 (23000) at line 5: Duplicate entry '…'",
		},
		{
			name: "a value holding its own quote is blanked whole",
			edit: func(e *verifyEnv, _ *fake.Fake) {
				e.load = fake.ExecScript{Exit: 1, Stderr: "ERROR 1062 (23000) at line 5: Duplicate entry 'O'Brien-secret' for key 'users.name'"}
			},
			status: verifyBad, detail: "ERROR 1062 (23000) at line 5: Duplicate entry '…'",
		},
		{
			name: "no error line keeps the output out",
			edit: func(e *verifyEnv, _ *fake.Fake) {
				e.load = fake.ExecScript{Exit: 1, Stderr: "DETAIL:  Key (email)=(secret@x.com) already exists."}
			},
			status: verifyBad, detail: "it failed without saying why",
		},
		{
			name:   "free disk unreadable",
			edit:   func(_ *verifyEnv, ag *fake.Fake) { ag.Fail["docker.free"] = errors.New("no answer") },
			status: verifyNotRun, detail: "could not read the free disk", noScratch: true,
		},
		{
			name:   "free memory unreadable",
			edit:   func(_ *verifyEnv, ag *fake.Fake) { ag.Fail["host.metrics"] = errors.New("no answer") },
			status: verifyNotRun, detail: "could not read the server's free memory", noScratch: true,
		},
		{
			name:   "free memory reads as none",
			edit:   func(_ *verifyEnv, ag *fake.Fake) { ag.Metrics = agent.HostMetrics{} },
			status: verifyNotRun, detail: "could not read the server's free memory", noScratch: true,
		},
		{
			name: "a password warning is not the reason",
			edit: func(e *verifyEnv, _ *fake.Fake) {
				e.load = fake.ExecScript{Exit: 1, Stderr: "mysql: [Warning] Using a password on the command line interface can be insecure."}
			},
			status: verifyBad, detail: "it failed without saying why",
		},
		{
			name:   "spool cannot be read",
			edit:   func(_ *verifyEnv, ag *fake.Fake) { ag.Fail["fs.openarchive"] = errors.New("read failed") },
			status: verifyNotRun, detail: "could not read the spooled dump: read failed",
		},
		{
			name:   "too little disk",
			edit:   func(_ *verifyEnv, ag *fake.Fake) { ag.DockerFree = 1 << 30 },
			status: verifyNotRun, detail: "free disk where Docker keeps its data and there is 1024 MiB", noScratch: true,
		},
		{
			name: "throwaway killed for memory",
			edit: func(e *verifyEnv, _ *fake.Fake) {
				e.load = fake.ExecScript{Exit: 1, Stderr: "ERROR 2013 (HY000) at line 924: Lost connection to MySQL server during query"}
			},
			status: verifyNotRun, detail: "out of its 1024 MiB of memory",
		},
		{
			name: "throwaway gone after the load",
			edit: func(e *verifyEnv, _ *fake.Fake) {
				e.load = fake.ExecScript{Exit: 2, Stderr: "psql: error: something odd"}
				e.goneAfterLoad = true
			},
			status: verifyNotRun, detail: "stopped during the load",
		},
		{
			name:   "cut short",
			edit:   func(e *verifyEnv, _ *fake.Fake) { e.dump = "CREATE TABLE public.users (id int);\n" },
			status: verifyBad, detail: "cut short",
		},
		{
			name:   "live table missing from the dump",
			edit:   func(e *verifyEnv, _ *fake.Fake) { e.counts = "public.users\t1200\n" },
			status: verifyBad, detail: "tables the dump does not: public.orders",
		},
		{
			// The tail of stderr can start inside a DETAIL line's row, which
			// may hold the word ERROR; only a line the mark starts counts.
			name: "a row holding ERROR is not the error line",
			edit: func(e *verifyEnv, _ *fake.Fake) {
				e.load = fake.ExecScript{Exit: 3, Stderr: "ob ERROR: secret-value, 12)\nCONTEXT:  COPY jobs, line 5"}
			},
			status: verifyBad, detail: "the dump did not load into a fresh database: it failed without saying why",
		},
		{
			name:   "no memory used is a bad reading",
			edit:   func(_ *verifyEnv, ag *fake.Fake) { ag.Metrics.MemoryUsed = 0 },
			status: verifyNotRun, detail: "could not read the server's free memory", noScratch: true,
		},
		{
			name:   "no memory free is a bad reading",
			edit:   func(_ *verifyEnv, ag *fake.Fake) { ag.Metrics.MemoryUsed = ag.Metrics.MemoryTotal },
			status: verifyNotRun, detail: "could not read the server's free memory", noScratch: true,
		},
		{
			name:   "too little memory",
			edit:   func(_ *verifyEnv, ag *fake.Fake) { ag.Metrics.MemoryUsed = 8<<30 - 600<<20 },
			status: verifyNotRun, detail: "needs 1280 MiB of free memory and the server has 600 MiB", noScratch: true,
		},
		{
			name:   "throwaway never ready",
			edit:   func(e *verifyEnv, _ *fake.Fake) { e.readyExit = 1 },
			status: verifyNotRun, detail: "did not start",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, ag, q := newRunEnv(t)
			env := newVerifyEnv()
			env.install(ag)
			if tt.edit != nil {
				tt.edit(env, ag)
			}
			ctx := context.Background()
			ready, poll := verifyReadyTimeout, verifyPoll
			verifyReadyTimeout, verifyPoll = 50*time.Millisecond, 10*time.Millisecond
			t.Cleanup(func() { verifyReadyTimeout, verifyPoll = ready, poll })
			rec, err := s.Run(ctx, "shop", "manual", "local", true)
			if err != nil {
				t.Fatal(err)
			}
			if rec.Status != "done" {
				t.Fatalf("status = %s (%s); a failed check must not fail the backup", rec.Status, rec.Error.String)
			}
			if rec.VerifyStatus != tt.status || !strings.Contains(rec.VerifyDetail, tt.detail) {
				t.Fatalf("verify = %s %q, want %s containing %q", rec.VerifyStatus, rec.VerifyDetail, tt.status, tt.detail)
			}
			if strings.Contains(rec.VerifyDetail, "secret") {
				t.Fatalf("detail quotes the failing row: %q", rec.VerifyDetail)
			}
			if tt.wantTables > 0 && (!rec.VerifyTables.Valid || rec.VerifyTables.Int64 != tt.wantTables) {
				t.Fatalf("verify_tables = %+v", rec.VerifyTables)
			}
			if rec.Sha256 == "" {
				t.Fatal("no sha256 recorded")
			}
			if len(ag.Scratch) != 0 {
				t.Fatalf("throwaway databases left behind: %v", ag.Scratch)
			}
			started := false
			for _, c := range ag.Calls {
				started = started || strings.HasPrefix(c, "docker.startscratch")
			}
			if started == tt.noScratch {
				t.Fatalf("throwaway started = %v, want %v; calls %v", started, !tt.noScratch, ag.Calls)
			}
			stored, err := q.GetBackup(ctx, db.GetBackupParams{Name: "shop", ID: rec.ID})
			if err != nil || stored.VerifyStatus != tt.status {
				t.Fatalf("stored verify = %q, %v", stored.VerifyStatus, err)
			}
		})
	}
}

func TestVerifyNothingToCheck(t *testing.T) {
	s, ag, _ := newRunEnv(t)
	ag.Containers = []agent.Container{{ID: "web", ComposeProject: "shop", ComposeService: "web", Image: "nginx", State: "running"}}
	rec, err := s.Run(context.Background(), "shop", "manual", "local", true)
	if err != nil {
		t.Fatal(err)
	}
	if rec.VerifyStatus != verifyNothing {
		t.Fatalf("verify = %q, want nothing", rec.VerifyStatus)
	}
	rec, err = s.Run(context.Background(), "shop", "manual", "local", false)
	if err != nil || rec.VerifyStatus != "" {
		t.Fatalf("unasked check recorded %q, %v", rec.VerifyStatus, err)
	}
}

func TestRestoreRefusesAChangedArchive(t *testing.T) {
	s, ag, _ := newRunEnv(t)
	newVerifyEnv().install(ag)
	ctx := context.Background()
	rec, err := s.Run(ctx, "shop", "manual", "local", false)
	if err != nil {
		t.Fatal(err)
	}
	ag.CorruptArchives[rec.Path] = true
	before := len(ag.Calls)
	err = s.Restore(ctx, "shop", rec.ID, nil, "")
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("restore of a changed archive: %v", err)
	}
	for _, c := range ag.Calls[before:] {
		if strings.HasPrefix(c, "fs.restore(") {
			t.Fatalf("restore went ahead: %v", ag.Calls[before:])
		}
	}
	delete(ag.CorruptArchives, rec.Path)
	if err := s.Restore(ctx, "shop", rec.ID, nil, ""); err != nil {
		t.Fatalf("restore of the archive as written: %v", err)
	}
}

func TestVerifyDue(t *testing.T) {
	s, ag, q := newRunEnv(t)
	newVerifyEnv().install(ag)
	ctx := context.Background()
	p, err := q.GetProjectByName(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if verifyDue(VerifyOff, "", now) || !verifyDue(VerifyEvery, now.Format(time.RFC3339), now) {
		t.Fatal("off or every gave the wrong answer")
	}
	if !verifyDue(VerifyWeekly, "", now) {
		t.Fatal("weekly with no check yet should verify")
	}
	if err := q.UpsertBackupSchedule(ctx, db.UpsertBackupScheduleParams{ProjectID: p.ID, Interval: "daily",
		Destination: "local", RetentionCount: 1, Enabled: 1, Verify: VerifyWeekly}); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Run(ctx, "shop", "scheduled", "local", true)
	if err != nil || rec.VerifyStatus != verifyOK {
		t.Fatalf("run = %s, %v", rec.VerifyStatus, err)
	}
	// Retention may delete the backup that checked; the schedule keeps when.
	if err := q.DeleteBackup(ctx, rec.ID); err != nil {
		t.Fatal(err)
	}
	sched, err := q.GetBackupSchedule(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sched.VerifyAttemptedAt != rec.CreatedAt {
		t.Fatalf("attempted at %q, want the backup's start %q", sched.VerifyAttemptedAt, rec.CreatedAt)
	}
	started, err := time.Parse(time.RFC3339, rec.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if verifyDue(VerifyWeekly, sched.VerifyAttemptedAt, started.Add(6*24*time.Hour)) {
		t.Fatal("weekly verified again within the week")
	}
	// The seventh daily run, starting a minute earlier on the clock than
	// the run that checked, checks again.
	if !verifyDue(VerifyWeekly, sched.VerifyAttemptedAt, started.Add(7*24*time.Hour-time.Minute)) {
		t.Fatal("weekly did not verify on the seventh day")
	}
	// Saving the schedule keeps the time.
	if err := q.UpsertBackupSchedule(ctx, db.UpsertBackupScheduleParams{ProjectID: p.ID, Interval: "daily",
		Destination: "local", RetentionCount: 1, Enabled: 1, Verify: VerifyWeekly}); err != nil {
		t.Fatal(err)
	}
	if again, _ := q.GetBackupSchedule(ctx, p.ID); again.VerifyAttemptedAt != rec.CreatedAt {
		t.Fatalf("saving the schedule changed the check time to %q", again.VerifyAttemptedAt)
	}
}

// A check stopped with its backup says so, rather than that it ran out of
// its hour.
func TestVerifyStoppedSaysSo(t *testing.T) {
	s, ag, _ := newRunEnv(t)
	env := newVerifyEnv()
	env.install(ag)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A real exec ends with its context, so the load fails as it stops.
	env.onLoad = cancel
	env.load = fake.ExecScript{Exit: 1, Stderr: "psql: error: connection lost"}
	rec, _ := s.Run(ctx, "shop", "manual", "local", true)
	if rec.VerifyStatus != verifyNotRun || rec.VerifyDetail != "the check stopped before it finished" {
		t.Fatalf("verify = %s %q", rec.VerifyStatus, rec.VerifyDetail)
	}

	// Stopped while counting, the step after the load.
	env = newVerifyEnv()
	env.install(ag)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	exec := ag.ExecFunc
	ag.ExecFunc = func(id string, cmd []string) (fake.ExecScript, bool) {
		if line := strings.Join(cmd, " "); strings.HasPrefix(id, "scratch-") && strings.Contains(line, "count") {
			cancel()
			return fake.ExecScript{Exit: 1, Stderr: "psql: error: connection lost"}, true
		}
		return exec(id, cmd)
	}
	rec, _ = s.Run(ctx, "shop", "manual", "local", true)
	if rec.VerifyStatus != verifyNotRun || rec.VerifyDetail != "the check stopped before it finished" {
		t.Fatalf("stopped while counting: verify = %s %q", rec.VerifyStatus, rec.VerifyDetail)
	}
}

// A tick reads the clock again for each schedule, since an earlier
// project's backup can take hours and the check is due from the real start.
func TestTickVerifiesByTheTimeTheBackupStarts(t *testing.T) {
	s, ag, q := newRunEnv(t)
	newVerifyEnv().install(ag)
	ctx := context.Background()
	p, err := q.GetProjectByName(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertBackupSchedule(ctx, db.UpsertBackupScheduleParams{ProjectID: p.ID, Interval: "daily",
		Destination: "local", RetentionCount: 5, Enabled: 1, Verify: VerifyWeekly}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC()
	// Not due at the tick's start, due two hours on.
	at := t0.Add(-verifyWeek + 30*time.Minute).Format(time.RFC3339)
	if err := q.SetVerifyAttempt(ctx, db.SetVerifyAttemptParams{VerifyAttemptedAt: at, ProjectID: p.ID}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	old := tickNow
	tickNow = func() time.Time { calls++; return t0.Add(time.Duration(calls-1) * 2 * time.Hour) }
	t.Cleanup(func() { tickNow = old })
	s.tick(ctx)
	list, err := q.ListProjectBackups(ctx, "shop")
	if err != nil || len(list) != 1 {
		t.Fatalf("backups = %d, %v", len(list), err)
	}
	if list[0].VerifyStatus != verifyOK {
		t.Fatalf("verify = %s %q, want it checked", list[0].VerifyStatus, list[0].VerifyDetail)
	}
}

// A scheduled run skipped because the project's lock is held puts the
// schedule's last run back, so the next tick runs it instead of waiting a
// whole interval.
func TestTickRetriesASkippedSchedule(t *testing.T) {
	ctx := context.Background()
	for name, last := range map[string]sql.NullString{
		"never run":  {},
		"run before": {String: time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339), Valid: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, q := newRunEnv(t)
			p, err := q.GetProjectByName(ctx, "shop")
			if err != nil {
				t.Fatal(err)
			}
			if err := q.UpsertBackupSchedule(ctx, db.UpsertBackupScheduleParams{ProjectID: p.ID, Interval: "daily",
				Destination: "local", RetentionCount: 5, Enabled: 1, Verify: VerifyOff}); err != nil {
				t.Fatal(err)
			}
			due, err := q.ListDueSchedules(ctx)
			if err != nil || len(due) != 1 {
				t.Fatalf("schedules = %d, %v", len(due), err)
			}
			if err := q.SetScheduleRun(ctx, db.SetScheduleRunParams{ID: due[0].ID, LastRunAt: last}); err != nil {
				t.Fatal(err)
			}

			var logs bytes.Buffer
			s.logger = slog.New(slog.NewTextHandler(&logs, nil))
			s.start("shop") // a manual backup or a restore holds the lock
			s.tick(ctx)
			s.tick(ctx) // the lock is held for longer than a minute
			if n := strings.Count(logs.String(), "put off"); n != 1 {
				t.Errorf("logged the skip %d times over two ticks, want once", n)
			}
			if list, err := q.ListProjectBackups(ctx, "shop"); err != nil || len(list) != 0 {
				t.Fatalf("backups while locked = %d, %v", len(list), err)
			}
			due, err = q.ListDueSchedules(ctx)
			if err != nil || len(due) != 1 {
				t.Fatalf("schedules = %d, %v", len(due), err)
			}
			if due[0].LastRunAt != last {
				t.Fatalf("last run after the skip = %+v, want %+v", due[0].LastRunAt, last)
			}

			s.done("shop")
			s.tick(ctx)
			if list, err := q.ListProjectBackups(ctx, "shop"); err != nil || len(list) != 1 {
				t.Fatalf("backups on the next tick = %d, %v", len(list), err)
			}
		})
	}
}
