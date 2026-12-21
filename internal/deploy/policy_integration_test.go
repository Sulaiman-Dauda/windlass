//go:build integration

package deploy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windlass-dev/windlass/internal/agent/local"
	"github.com/windlass-dev/windlass/internal/events"
	"github.com/windlass-dev/windlass/internal/git"
	"github.com/windlass-dev/windlass/internal/jobs"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/registries"
	"github.com/windlass-dev/windlass/internal/secrets"
	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/migrations"
)

// A privileged service deploys, and the deploy log warns about it.
func TestRealDeployWarnsOnPrivileged(t *testing.T) {
	dir := t.TempDir()
	sqlDB, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		t.Fatal(err)
	}
	q := db.New(sqlDB)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	box, _ := secrets.New(bytes.Repeat([]byte{1}, 32))
	ag, err := local.New(local.Config{ProjectsDir: filepath.Join(dir, "projects")})
	if err != nil {
		t.Fatal(err)
	}
	proj := projects.New(q, ag, box, events.NewBus(), logger)
	runner := jobs.NewRunner(q, logger)
	dep := New(q, ag, proj, git.New(q, box, logger), registries.New(q, box, logger), runner, events.NewBus(), logger)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	const name = "windlass-it-policy-priv"
	t.Cleanup(func() {
		exec.Command("docker", "compose", "-p", name, "down", "--volumes", "--remove-orphans").Run()
	})
	compose := "services:\n  web:\n    image: nginx:alpine\n    privileged: true\n"
	if _, err := proj.Create(ctx, projects.CreateReq{Name: name, Compose: compose}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	d, err := dep.Deploy(ctx, name, "manual")
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	runnerCtx, stopRunner := context.WithCancel(ctx)
	defer stopRunner()
	go runner.Run(runnerCtx)

	var final db.Deployment
	for {
		if final, err = q.GetDeploymentByID(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		if final.Status == "succeeded" || final.Status == "failed" || final.Status == "cancelled" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timeout; status=%s", final.Status)
		case <-time.After(500 * time.Millisecond):
		}
	}
	evs, _ := dep.Events(ctx, d.ID, 0)
	var log strings.Builder
	for _, ev := range evs {
		log.WriteString(ev.Type + ": " + ev.Message + "\n")
	}
	if final.Status != "succeeded" {
		t.Fatalf("deployment %s: %s\n%s", final.Status, final.Error.String, log.String())
	}
	if !strings.Contains(log.String(), "warn: policy: web runs privileged") {
		t.Fatalf("no privileged warning in the deploy log:\n%s", log.String())
	}
}
