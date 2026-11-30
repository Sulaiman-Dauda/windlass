package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/windlass-dev/windlass/internal/projects"
)

// While a restore holds the project, nothing that deploys it or starts its
// services begins; a webhook deploy waits and starts on release.
func TestRestoreHoldStopsDeploys(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first, err := e.deploy.Deploy(ctx, "app", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if d := e.runUntilFinished(t, first.ID); d.Status != "succeeded" {
		t.Fatalf("first deployment = %s", d.Status)
	}

	release, err := e.deploy.HoldForRestore(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.deploy.Deploy(ctx, "app", "manual"); !errors.Is(err, ErrRestoreInProgress) {
		t.Errorf("deploy during a restore = %v, want ErrRestoreInProgress", err)
	}
	if _, err := e.deploy.Rollback(ctx, "app", first.Number); !errors.Is(err, ErrRestoreInProgress) {
		t.Errorf("rollback during a restore = %v, want ErrRestoreInProgress", err)
	}
	if _, err := e.deploy.HoldForRestore(ctx, "app"); !errors.Is(err, ErrRestoreInProgress) {
		t.Errorf("second restore = %v, want ErrRestoreInProgress", err)
	}
	if _, err := e.deploy.BeginStart("app"); !errors.Is(err, ErrRestoreInProgress) {
		t.Errorf("start during a restore = %v, want ErrRestoreInProgress", err)
	}
	// A staging seeded from the project would copy half restored volumes.
	if _, err := e.deploy.projects.Create(ctx, projects.CreateReq{Name: "app-staging"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.deploy.DeployFirst(ctx, "app-staging", "app"); !errors.Is(err, ErrRestoreInProgress) {
		t.Errorf("staging seeded during a restore = %v, want ErrRestoreInProgress", err)
	}
	// Another project is not held.
	if _, err := e.deploy.Deploy(ctx, "app-staging", "manual"); err != nil {
		t.Errorf("deploy of another project = %v", err)
	}

	d, w, err := e.deploy.DeployOrQueue(ctx, "app", "webhook")
	if err != nil || w == nil || d.ID != 0 {
		t.Fatalf("webhook during a restore = %+v, %+v, %v; want waiting", d, w, err)
	}
	if n := e.countDeployments(t); n != 1 {
		t.Fatalf("%d deployments of app during the restore, want the first only", n)
	}

	release(true)
	if n := e.countDeployments(t); n != 2 {
		t.Fatalf("%d deployments after the restore, want the waiting one", n)
	}
	if w := e.deploy.WaitingFor("app"); w != nil {
		t.Errorf("still waiting after release: %+v", w)
	}
	done, err := e.deploy.BeginStart("app")
	if err != nil {
		t.Fatalf("start after the restore = %v", err)
	}
	done()
}

// A restore does not begin under a running deployment or a start.
func TestRestoreHoldWaitsForNothingRunning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	first, err := e.deploy.Deploy(ctx, "app", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.deploy.HoldForRestore(ctx, "app"); !errors.Is(err, ErrDeployInProgress) {
		t.Fatalf("restore during a deploy = %v, want ErrDeployInProgress", err)
	}
	e.runUntilFinished(t, first.ID)

	done1, err := e.deploy.BeginStart("app")
	if err != nil {
		t.Fatal(err)
	}
	done2, err := e.deploy.BeginStart("app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.deploy.HoldForRestore(ctx, "app"); !errors.Is(err, ErrServicesStarting) {
		t.Fatalf("restore during a start = %v, want ErrServicesStarting", err)
	}
	done1()
	if _, err := e.deploy.HoldForRestore(ctx, "app"); !errors.Is(err, ErrServicesStarting) {
		t.Fatalf("restore with one start left = %v, want ErrServicesStarting", err)
	}
	done2()
	release, err := e.deploy.HoldForRestore(ctx, "app")
	if err != nil {
		t.Fatalf("restore once idle = %v", err)
	}
	release(true)
}

// A staging's first deployment copies the project's volumes from its own
// job, so a restore of the project waits for it as for its own deploys.
func TestRestoreHoldWaitsForStagingCopy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.deploy.projects.Create(ctx, projects.CreateReq{Name: "app-staging"}); err != nil {
		t.Fatal(err)
	}
	d, err := e.deploy.DeployFirst(ctx, "app-staging", "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.deploy.HoldForRestore(ctx, "app"); !errors.Is(err, ErrStagingCopying) {
		t.Fatalf("restore while a staging copies = %v, want ErrStagingCopying", err)
	}
	e.runUntilFinished(t, d.ID)
	release, err := e.deploy.HoldForRestore(ctx, "app")
	if err != nil {
		t.Fatalf("restore once the copy ended = %v", err)
	}
	release(true)
}

// A restore that fails may leave the project part restored, so the deploy
// that waited for it is dropped with an event, not started on top.
func TestFailedRestoreDropsTheWaitingDeploy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	first, err := e.deploy.Deploy(ctx, "app", "manual")
	if err != nil {
		t.Fatal(err)
	}
	e.runUntilFinished(t, first.ID)
	evs, stop := e.deploy.bus.Subscribe("deployment")
	defer stop()
	release, err := e.deploy.HoldForRestore(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, w, err := e.deploy.DeployOrQueue(ctx, "app", "webhook"); err != nil || w == nil {
		t.Fatalf("webhook during a restore = %+v, %v; want waiting", w, err)
	}
	release(false)
	if n := e.countDeployments(t); n != 1 {
		t.Fatalf("%d deployments after a failed restore, want the first only", n)
	}
	if w := e.deploy.WaitingFor("app"); w != nil {
		t.Errorf("still waiting after a failed restore: %+v", w)
	}
	for found := false; !found; {
		select {
		case ev := <-evs:
			found = ev.Type == "deployment.waiting_failed" && strings.Contains(fmt.Sprint(ev.Data), "part restored")
		case <-time.After(2 * time.Second):
			t.Fatal("no deployment.waiting_failed event")
		}
	}
	// The project is free again for a deploy someone starts by hand.
	if _, err := e.deploy.Deploy(ctx, "app", "manual"); err != nil {
		t.Fatalf("deploy after the failed restore = %v", err)
	}
}
