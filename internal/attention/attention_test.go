package attention

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/agent/fake"
	"github.com/windlass-dev/windlass/internal/backups"
	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/internal/update"
	"github.com/windlass-dev/windlass/migrations"
)

type env struct {
	q     *db.Queries
	agent *fake.Fake
	panel *panelStub
	up    *updateStub
	svc   *Service
}

type panelStub struct{ host string }

func (p *panelStub) PanelDomain(context.Context) (string, error) { return p.host, nil }

type updateStub struct {
	rel   update.Release
	err   error
	calls atomic.Int32
}

func (u *updateStub) Check(context.Context) (update.Release, error) {
	u.calls.Add(1)
	return u.rel, u.err
}

func newEnv(t *testing.T) *env {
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
	ag := fake.New()
	panel := &panelStub{}
	up := &updateStub{}
	svc := New(q, ag, panel, up, slog.New(slog.NewTextHandler(io.Discard, nil)))
	svc.TTL = 0
	// go test runs a binary the test user owns; only the binary owner
	// tests turn this on.
	svc.ServiceOwnsBinary = func() bool { return false }
	return &env{q: q, agent: ag, panel: panel, up: up, svc: svc}
}

func (e *env) project(t *testing.T, name string) db.Project {
	t.Helper()
	p, err := e.q.CreateProject(context.Background(), db.CreateProjectParams{Name: name, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (e *env) deploy(t *testing.T, p db.Project, status, step, errText, line string) {
	t.Helper()
	ctx := context.Background()
	d, err := e.q.CreateDeployment(ctx, db.CreateDeploymentParams{ProjectID: p.ID, ProjectID_2: p.ID, TriggeredBy: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.q.FinishDeployment(ctx, db.FinishDeploymentParams{Status: status,
		Error: sql.NullString{String: errText, Valid: errText != ""}, ID: d.ID}); err != nil {
		t.Fatal(err)
	}
	if step != "" {
		if err := e.q.RecordDeploymentFailure(ctx, db.RecordDeploymentFailureParams{
			FailedStep: sql.NullString{String: step, Valid: true},
			ErrorLine:  sql.NullString{String: line, Valid: line != ""}, ID: d.ID}); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *env) list(t *testing.T) []Item {
	t.Helper()
	l, err := e.svc.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if l.CheckedAt.IsZero() {
		t.Error("checked_at unset")
	}
	return l.Items
}

func kinds(items []Item) string {
	var k []string
	for _, i := range items {
		k = append(k, i.Kind+":"+i.Project)
	}
	return strings.Join(k, " ")
}

func TestEmptyServerHasNothing(t *testing.T) {
	e := newEnv(t)
	if items := e.list(t); len(items) != 0 {
		t.Fatalf("items = %+v", items)
	}
}

func TestLatestFailedDeployOnly(t *testing.T) {
	e := newEnv(t)
	shop := e.project(t, "shop")
	e.deploy(t, shop, "succeeded", "", "", "")
	e.deploy(t, shop, "failed", "pulling", "docker compose pull: exit status 1\nmore", "manifest for acme/web:1.9 not found")
	// A failure followed by a success is history, not a row.
	blog := e.project(t, "blog")
	e.deploy(t, blog, "failed", "building", "build failed", "")
	e.deploy(t, blog, "succeeded", "", "", "")
	// Never succeeded.
	api := e.project(t, "api")
	e.deploy(t, api, "failed", "verifying", "service web is unhealthy", "")

	items := e.list(t)
	if got := kinds(items); got != "deploy_failed:api deploy_failed:shop" {
		t.Fatalf("items = %s", got)
	}
	shopItem := items[1]
	if shopItem.Title != "shop: deploy #2 failed while pulling images" {
		t.Errorf("title = %q", shopItem.Title)
	}
	if shopItem.Detail != "manifest for acme/web:1.9 not found. The last successful deploy is #1." {
		t.Errorf("detail = %q", shopItem.Detail)
	}
	if shopItem.Tone != ToneError || shopItem.Link != "/projects/shop/deployments" {
		t.Errorf("item = %+v", shopItem)
	}
	if items[0].Title != "api: deploy #1 failed its health checks" ||
		items[0].Detail != "service web is unhealthy. No deploy of this project has succeeded yet." {
		t.Errorf("api = %+v", items[0])
	}
}

func TestDiskThresholdAndSetting(t *testing.T) {
	e := newEnv(t)
	e.agent.Metrics = agent.HostMetrics{DiskUsed: 84 << 30, DiskTotal: 100 << 30}
	if items := e.list(t); len(items) != 0 {
		t.Fatalf("84%% is under the default 85%%: %+v", items)
	}
	e.agent.Metrics.DiskUsed = 85 << 30
	items := e.list(t)
	if len(items) != 1 || items[0].Kind != KindDisk || items[0].Title != "Disk is 85% full" ||
		items[0].Detail != "15.0 GiB free of 100 GiB on the projects volume." {
		t.Fatalf("items = %+v", items)
	}

	ctx := context.Background()
	if err := e.q.SetSetting(ctx, db.SetSettingParams{Key: DiskPercentSetting, Value: "90"}); err != nil {
		t.Fatal(err)
	}
	if items := e.list(t); len(items) != 0 {
		t.Fatalf("threshold 90: %+v", items)
	}
	// Nonsense falls back to the default rather than switching the row off.
	if err := e.q.SetSetting(ctx, db.SetSettingParams{Key: DiskPercentSetting, Value: "100"}); err != nil {
		t.Fatal(err)
	}
	if items := e.list(t); len(items) != 1 {
		t.Fatalf("threshold 100 must fall back to 85: %+v", items)
	}
}

func TestVolumesWithoutSchedule(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	db1 := e.project(t, "database")
	backed := e.project(t, "backed")
	e.project(t, "stateless")
	staging := e.project(t, "database-staging")
	if err := e.q.SetProjectStagingOf(ctx, db.SetProjectStagingOfParams{
		StagingOf: sql.NullString{String: "database", Valid: true}, ID: staging.ID}); err != nil {
		t.Fatal(err)
	}
	if err := e.q.UpsertBackupSchedule(ctx, db.UpsertBackupScheduleParams{ProjectID: backed.ID,
		Interval: "daily", Destination: "local", RetentionCount: 7, Enabled: 1}); err != nil {
		t.Fatal(err)
	}
	// A disabled schedule is no schedule.
	if err := e.q.UpsertBackupSchedule(ctx, db.UpsertBackupScheduleParams{ProjectID: db1.ID,
		Interval: "daily", Destination: "local", RetentionCount: 7, Enabled: 0}); err != nil {
		t.Fatal(err)
	}
	e.agent.Containers = []agent.Container{
		{ComposeProject: "database", ComposeService: "db", Volumes: []string{"database_pgdata"}},
		{ComposeProject: "database", ComposeService: "cache", Volumes: []string{"database_redis", "database_pgdata"}},
		{ComposeProject: "backed", Volumes: []string{"backed_data"}},
		{ComposeProject: "stateless"},
		{ComposeProject: "database-staging", Volumes: []string{"database-staging_pgdata"}},
	}
	items := e.list(t)
	if got := kinds(items); got != "no_backup:database" {
		t.Fatalf("items = %s", got)
	}
	if items[0].Title != "database has volumes and no backup schedule" ||
		!strings.HasPrefix(items[0].Detail, "Volumes pgdata, redis. ") ||
		items[0].Link != "/projects/database/backups" {
		t.Errorf("item = %+v", items[0])
	}

	// Docker down: the rows that need it go, the rest stay.
	e.agent.Fail["docker.list"] = errors.New("docker down")
	e.agent.Metrics = agent.HostMetrics{DiskUsed: 99, DiskTotal: 100}
	if got := kinds(e.list(t)); got != "disk:" {
		t.Fatalf("with docker down = %s", got)
	}
}

func TestProxyOnlyWhenSomethingUsesIt(t *testing.T) {
	e := newEnv(t)
	e.agent.ProxyAvailable = false
	if items := e.list(t); len(items) != 0 {
		t.Fatalf("no domains, Caddy down is not a row: %+v", items)
	}
	e.panel.host = "panel.example.com"
	if got := kinds(e.list(t)); got != "proxy:" {
		t.Fatalf("panel domain = %s", got)
	}
	e.panel.host = ""
	p := e.project(t, "site")
	if _, err := e.q.CreateDomain(context.Background(), db.CreateDomainParams{ProjectID: p.ID,
		Hostname: "site.example.com", Service: "web", ContainerPort: 80}); err != nil {
		t.Fatal(err)
	}
	if got := kinds(e.list(t)); got != "proxy:" {
		t.Fatalf("project domain = %s", got)
	}
	e.agent.ProxyAvailable = true
	if items := e.list(t); len(items) != 0 {
		t.Fatalf("Caddy up: %+v", items)
	}
}

func TestUpdateCheckedInBackgroundAndCached(t *testing.T) {
	e := newEnv(t)
	e.up.rel = update.Release{Version: "v0.63", CurrentVer: "v0.62", UpdateReady: true, ApplySupported: true}

	// The first list never waits for GitHub.
	if items := e.list(t); len(items) != 0 {
		t.Fatalf("first list = %+v", items)
	}
	waitFor(t, func() bool {
		e.svc.upMu.Lock()
		defer e.svc.upMu.Unlock()
		return !e.svc.upRunning && e.up.calls.Load() == 1
	})
	items := e.list(t)
	if len(items) != 1 || items[0].Kind != KindUpdate || items[0].Title != "Windlass v0.63 is available" {
		t.Fatalf("items = %+v", items)
	}
	e.list(t)
	if n := e.up.calls.Load(); n != 1 {
		t.Errorf("update checked %d times, want once while cached", n)
	}
}

func TestUpdateFailureWaitsToRetry(t *testing.T) {
	e := newEnv(t)
	e.up.err = errors.New("rate limited")
	e.list(t)
	waitFor(t, func() bool {
		e.svc.upMu.Lock()
		defer e.svc.upMu.Unlock()
		return !e.svc.upRunning && e.up.calls.Load() == 1
	})
	e.list(t)
	e.list(t)
	time.Sleep(20 * time.Millisecond)
	if n := e.up.calls.Load(); n != 1 {
		t.Errorf("failed check retried %d times inside UpdateRetry", n)
	}
}

func TestListIsCached(t *testing.T) {
	e := newEnv(t)
	e.svc.TTL = time.Hour
	e.list(t)
	before := len(e.agent.Calls)
	e.list(t)
	if after := len(e.agent.Calls); after != before {
		t.Errorf("a cached list called the agent: %v", e.agent.Calls[before:])
	}
	e.svc.Invalidate()
	e.list(t)
	if len(e.agent.Calls) == before {
		t.Error("Invalidate did not force a new check")
	}
}

func TestOrderErrorsFirst(t *testing.T) {
	e := newEnv(t)
	e.agent.Metrics = agent.HostMetrics{DiskUsed: 95, DiskTotal: 100}
	p := e.project(t, "zed")
	e.deploy(t, p, "failed", "applying", "up failed", "")
	if got := kinds(e.list(t)); got != "deploy_failed:zed disk:" {
		t.Fatalf("order = %s", got)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The list is shared, so a request that ends mid-check must not leave a
// false Caddy row cached for everyone.
func TestCancelledRequestDoesNotCacheAFalseRow(t *testing.T) {
	e := newEnv(t)
	e.svc.TTL = time.Hour
	e.panel.host = "panel.example.com"
	e.agent.ProxyAvailable = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l, err := e.svc.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := kinds(l.Items); got != "" {
		t.Fatalf("items = %s", got)
	}
}

func TestCaddyResumeRow(t *testing.T) {
	e := newEnv(t)
	e.agent.Resume = agent.ResumeOff
	if items := e.list(t); len(items) != 0 {
		t.Fatalf("no domains, resume is not a row: %+v", items)
	}
	e.panel.host = "panel.example.com"
	items := e.list(t)
	if got := kinds(items); got != "caddy_resume:" {
		t.Fatalf("resume off = %s", got)
	}
	if items[0].Command != ResumeCommand || items[0].Tone != ToneWarn {
		t.Errorf("row = %+v", items[0])
	}
	e.agent.ProxyAvailable = false
	if got := kinds(e.list(t)); got != "proxy:" {
		t.Fatalf("Caddy down shows only the proxy row: %s", got)
	}
	e.agent.ProxyAvailable = true
	e.agent.Resume = agent.ResumeIgnoresCaddyfile
	if items := e.list(t); len(items) != 1 || items[0].Command != UndoResumeCommand {
		t.Fatalf("drop-in over a changed Caddyfile: %+v", items)
	}
	for _, state := range []agent.CaddyResume{agent.ResumeOn, agent.ResumeNotOurs} {
		e.agent.Resume = state
		if items := e.list(t); len(items) != 0 {
			t.Fatalf("%s: %+v", state, items)
		}
	}
}

func TestBinaryOwnerItem(t *testing.T) {
	e := newEnv(t)
	if items := e.list(t); len(items) != 0 {
		t.Fatalf("root-owned binary listed %+v", items)
	}
	e.svc.ServiceOwnsBinary = func() bool { return true }
	items := e.list(t)
	if len(items) != 1 || items[0].Kind != KindBinaryOwner || items[0].Command != BinaryOwnerCommand {
		t.Fatalf("items = %+v", items)
	}
}

// Two or more backup rows become one, and two or more drift rows another,
// each in the place of its first row and keeping the rows it replaced. A
// single row of a kind and every other kind pass through unchanged.
func TestGroupFoldsBackupAndDriftRows(t *testing.T) {
	in := []Item{
		{Kind: KindDeployFailed, Tone: ToneError, Project: "shop", Title: "shop: deploy #3 failed"},
		{Kind: KindNoBackup, Tone: ToneInfo, Project: "a", Title: "a has a volume and no backup schedule", Link: "/projects/a/backups"},
		{Kind: KindDrift, Tone: ToneInfo, Project: "c", Title: "c differs from its files"},
		{Kind: KindNoBackup, Tone: ToneInfo, Project: "b", Title: "b has volumes and no backup schedule", Link: "/projects/b/backups"},
		{Kind: KindUpdate, Tone: ToneInfo, Title: "Windlass v1 is available"},
	}
	before := len(in)
	got := Group(in)
	if len(in) != before || in[1].Group != nil {
		t.Fatal("Group changed the list it was given")
	}
	if len(got) != 4 {
		t.Fatalf("got %d rows, want 4: %+v", len(got), got)
	}
	if got[0].Kind != KindDeployFailed || got[2].Kind != KindDrift || got[2].Group != nil || got[3].Kind != KindUpdate {
		t.Errorf("other rows moved or changed: %+v", got)
	}
	b := got[1]
	if b.Kind != KindNoBackup || b.Tone != ToneInfo || b.Project != "" || b.Link != "" {
		t.Errorf("grouped row = %+v", b)
	}
	if b.Title != "2 projects have volumes and no backup schedule" {
		t.Errorf("title = %q", b.Title)
	}
	if len(b.Group) != 2 || b.Group[0].Project != "a" || b.Group[1].Project != "b" || b.Group[1].Link != "/projects/b/backups" {
		t.Errorf("group = %+v", b.Group)
	}

	in = append(in, Item{Kind: KindDrift, Tone: ToneInfo, Project: "d", Title: "d differs from its files"})
	got = Group(in)
	if len(got) != 4 || got[2].Title != "2 projects differ from their files" || len(got[2].Group) != 2 {
		t.Errorf("drift not grouped: %+v", got)
	}
}

func (e *env) backup(t *testing.T, p db.Project, kind, status, errText, dump, dumpErr string) {
	t.Helper()
	ctx := context.Background()
	b, err := e.q.CreateBackup(ctx, db.CreateBackupParams{ProjectID: p.ID, Kind: kind, Destination: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if status == "pending" {
		return
	}
	if err := e.q.FinishBackup(ctx, db.FinishBackupParams{Status: status,
		Error:       sql.NullString{String: errText, Valid: errText != ""},
		DbDump:      sql.NullString{String: dump, Valid: dump != ""},
		DbDumpError: sql.NullString{String: dumpErr, Valid: dumpErr != ""}, ID: b.ID}); err != nil {
		t.Fatal(err)
	}
}

func TestLatestBackupProblemOnly(t *testing.T) {
	e := newEnv(t)
	shop := e.project(t, "shop")
	e.backup(t, shop, "scheduled", "done", "", "included", "")
	e.backup(t, shop, "scheduled", "failed", "archive: open postgres/base: permission denied\nmore", "", "")
	// One still running does not hide the failure before it.
	e.backup(t, shop, "manual", "pending", "", "", "")
	// A failure followed by a good backup is history.
	blog := e.project(t, "blog")
	e.backup(t, blog, "manual", "failed", "S3 is not configured", "", "")
	e.backup(t, blog, "manual", "done", "", "none", "")
	// Done, but the dump it should hold is missing.
	api := e.project(t, "api")
	e.backup(t, api, "manual", "done", "", "failed", "database container api-db-1 is not running")

	items := e.list(t)
	if got := kinds(items); got != "backup_failed:api backup_failed:shop" {
		t.Fatalf("items = %s", got)
	}
	if items[0].Title != "api: the latest manual backup has no database dump" ||
		items[0].Detail != "database container api-db-1 is not running." {
		t.Errorf("api = %+v", items[0])
	}
	shopItem := items[1]
	if shopItem.Title != "shop: the latest scheduled backup failed" ||
		shopItem.Detail != "archive: open postgres/base: permission denied." {
		t.Errorf("shop = %+v", shopItem)
	}
	if shopItem.Tone != ToneError || shopItem.Link != "/projects/shop/backups" {
		t.Errorf("shop = %+v", shopItem)
	}
}

// A backup that finished but could not copy a volume whole is a problem; a
// volume left out on purpose is not.
func TestBackupWithFailedVolume(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for name, vols := range map[string]string{
		"shop": `[{"key":"uploads","name":"shop_uploads","status":"failed","reason":"a.jpg changed while it was copied"}]`,
		"blog": `[{"key":"a","status":"failed","reason":"x"},{"key":"b","status":"failed","reason":"y"}]`,
		"wiki": `[{"key":"cache","status":"skipped","reason":"left out in this project's backup settings"}]`,
	} {
		p := e.project(t, name)
		b, err := e.q.CreateBackup(ctx, db.CreateBackupParams{ProjectID: p.ID, Kind: "scheduled", Destination: "local"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.q.FinishBackup(ctx, db.FinishBackupParams{Status: "done", Volumes: vols,
			DbDump: sql.NullString{String: "none", Valid: true}, ID: b.ID}); err != nil {
			t.Fatal(err)
		}
	}
	items := e.list(t)
	if got := kinds(items); got != "backup_failed:blog backup_failed:shop" {
		t.Fatalf("items = %s", got)
	}
	if items[0].Title != "blog: the latest scheduled backup could not copy every volume" {
		t.Errorf("blog = %+v", items[0])
	}
	if items[1].Title != "shop: the latest scheduled backup could not copy volume uploads" ||
		items[1].Detail != "a.jpg changed while it was copied." {
		t.Errorf("shop = %+v", items[1])
	}
}

// The latest restore check of each project's dump decides: a later backup
// that did not check does not hide a failed check, a later passed one does.
func TestBackupUnverified(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	finish := func(p db.Project, verify, detail string) {
		t.Helper()
		b, err := e.q.CreateBackup(ctx, db.CreateBackupParams{ProjectID: p.ID, Kind: "scheduled", Destination: "local"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.q.FinishBackup(ctx, db.FinishBackupParams{Status: "done",
			DbDump:       sql.NullString{String: "included", Valid: true},
			VerifyStatus: verify, VerifyDetail: detail, ID: b.ID}); err != nil {
			t.Fatal(err)
		}
	}
	shop, blog, wiki, api := e.project(t, "shop"), e.project(t, "blog"), e.project(t, "wiki"), e.project(t, "api")
	docs := e.project(t, "docs")
	// shop checks weekly, so a backup in between without a check keeps the
	// problem; docs no longer checks, so its next backup clears it.
	if err := e.q.UpsertBackupSchedule(ctx, db.UpsertBackupScheduleParams{ProjectID: shop.ID, Interval: "daily",
		Destination: "local", RetentionCount: 7, Enabled: 1, Verify: "weekly"}); err != nil {
		t.Fatal(err)
	}
	finish(shop, "unverified", "the dump did not load into a fresh database: ERROR:  syntax error")
	finish(shop, "", "")
	finish(docs, "unverified", "x")
	finish(docs, "", "")
	finish(blog, "unverified", "x")
	finish(blog, "verified", "3 tables, 9 rows")
	finish(wiki, "not_run", "the check needs 768 MiB of free memory and the server has 300 MiB")
	finish(api, "nothing", "no database in this project to check")

	items := e.list(t)
	if got := kinds(items); got != "backup_unverified:shop backup_unverified:wiki" {
		t.Fatalf("items = %s", got)
	}
	if items[0].Tone != ToneError || items[0].Detail != "the dump did not load into a fresh database: ERROR:  syntax error." ||
		items[0].Link != "/projects/shop/backups" {
		t.Errorf("shop = %+v", items[0])
	}
	if items[1].Tone != ToneWarn || items[1].Title != "wiki: the database dump's restore check could not run" {
		t.Errorf("wiki = %+v", items[1])
	}
}

func TestBackupKeyChanged(t *testing.T) {
	const keyA = "age1aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1111"
	const keyB = "age1bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2222"
	ctx := context.Background()
	now := time.Now().UTC()
	at := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339) }
	tests := []struct {
		name   string
		rec    *backups.KeysUsed
		raw    string
		title  string
		detail []string
	}{
		{name: "nothing recorded"},
		{name: "first plain backup", rec: &backups.KeysUsed{Project: "shop"}},
		{
			name: "turned on", rec: &backups.KeysUsed{Keys: keyA, Project: "shop", Changed: at(time.Hour)},
			title: "Backups are now encrypted", detail: []string{"encrypted to age1aaaaaa…aa1111", "First seen on shop's backup of "},
		},
		{
			name: "turned off", rec: &backups.KeysUsed{Previous: keyA, Project: "shop", Changed: at(time.Hour)},
			title: "Backups are no longer encrypted", detail: []string{"Before, they were encrypted to age1aaaaaa…aa1111"},
		},
		{
			name: "swapped", rec: &backups.KeysUsed{Keys: keyB + "\n" + keyA, Previous: keyA, Project: "blog", Changed: at(6 * 24 * time.Hour)},
			title:  "Backups are encrypted to a new key",
			detail: []string{"age1bbbbbb…bb2222 and age1aaaaaa…aa1111, before to age1aaaaaa…aa1111", "blog's backup"},
		},
		{name: "a week on", rec: &backups.KeysUsed{Keys: keyA, Previous: keyB, Project: "shop", Changed: at(7 * 24 * time.Hour)}},
		// An unreadable record is skipped, not the whole list.
		{name: "unreadable", raw: "{"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			if tt.rec != nil || tt.raw != "" {
				raw, _ := json.Marshal(tt.rec)
				if tt.raw != "" {
					raw = []byte(tt.raw)
				}
				if err := e.q.SetSetting(ctx, db.SetSettingParams{Key: backups.KeysUsedSetting, Value: string(raw)}); err != nil {
					t.Fatal(err)
				}
			}
			items := e.list(t)
			if tt.title == "" {
				if len(items) != 0 {
					t.Fatalf("items = %s", kinds(items))
				}
				return
			}
			if len(items) != 1 {
				t.Fatalf("items = %s", kinds(items))
			}
			it := items[0]
			if it.Kind != KindBackupKeyChanged || it.Title != tt.title || it.Tone != ToneWarn || it.Link != "/settings/backups" {
				t.Fatalf("item = %+v", it)
			}
			for _, d := range tt.detail {
				if !strings.Contains(it.Detail, d) {
					t.Errorf("detail %q lacks %q", it.Detail, d)
				}
			}
		})
	}
}

// The cases match web/src/ui/format.test.ts, so the panel and the UI agree.
func TestFormatBytesMatchesTheUI(t *testing.T) {
	for b, want := range map[uint64]string{
		0:               "0 B",
		512:             "512 B",
		1536:            "1.5 KiB",
		512 << 20:       "512 MiB",
		3 << 29:         "1.5 GiB",
		17 << 29:        "8.5 GiB",
		150 << 30:       "150 GiB",
		2057 << 30 / 10: "206 GiB",
		1280:            "1.3 KiB",
		201 << 29:       "101 GiB",
		2 << 40:         "2.0 TiB",
		2048 << 40:      "2048 TiB",
	} {
		if got := FormatBytes(b); got != want {
			t.Errorf("FormatBytes(%d) = %q, want %q", b, got, want)
		}
	}
}
