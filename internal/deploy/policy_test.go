package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
)

// Policy findings go to the deploy log while preparing, as warnings, the
// egress hint as a plain line, and the deployment still succeeds.
func TestDeployLogsPolicyFindings(t *testing.T) {
	e := newEnv(t)
	e.agent.Resolved["app"] = agent.ResolvedConfig{Services: map[string]agent.ResolvedService{
		"web": {Image: "nginx:alpine", Privileged: true},
		"db":  {Image: "postgres:16"},
	}}
	d, err := e.deploy.Deploy(context.Background(), "app", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if final := e.runUntilFinished(t, d.ID); final.Status != "succeeded" {
		t.Fatalf("status = %s, error = %s", final.Status, final.Error.String)
	}
	msgs := e.eventMessages(t, d.ID)
	has := func(prefix string) bool {
		return slices.ContainsFunc(msgs, func(m string) bool { return strings.HasPrefix(m, prefix) })
	}
	if !has("warn: policy: web runs privileged") {
		t.Errorf("no privileged warning in the log:\n%s", strings.Join(msgs, "\n"))
	}
	if !has("log: policy suggestion: db ") {
		t.Errorf("no egress suggestion in the log:\n%s", strings.Join(msgs, "\n"))
	}
	if has("warn: policy suggestion") {
		t.Error("a suggestion was logged as a warning")
	}
}

// A healthy compose file adds nothing to the deploy log.
func TestDeployQuietWithoutFindings(t *testing.T) {
	e := newEnv(t)
	d, err := e.deploy.Deploy(context.Background(), "app", "manual")
	if err != nil {
		t.Fatal(err)
	}
	e.runUntilFinished(t, d.ID)
	for _, m := range e.eventMessages(t, d.ID) {
		if strings.Contains(m, "policy") {
			t.Errorf("unexpected policy line: %s", m)
		}
	}
}

// A policy check that cannot read the files says so in the log, and the
// deploy goes on.
func TestDeployGoesOnWhenPolicyCannotRead(t *testing.T) {
	e := newEnv(t)
	e.agent.Resolved["app"] = agent.ResolvedConfig{Files: []string{"compose.yaml"},
		Services: map[string]agent.ResolvedService{"web": {Image: "nginx:alpine", Privileged: true}}}
	e.agent.Fail = map[string]error{"fs.list": errors.New("disk gone")}
	d, err := e.deploy.Deploy(context.Background(), "app", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if final := e.runUntilFinished(t, d.ID); final.Status != "succeeded" {
		t.Fatalf("status = %s, error = %s", final.Status, final.Error.String)
	}
	msgs := strings.Join(e.eventMessages(t, d.ID), "\n")
	if !strings.Contains(msgs, "log: policy: compose.yaml could not be read, so it was not checked for keys.") ||
		!strings.Contains(msgs, "warn: policy: web runs privileged") {
		t.Errorf("deploy log:\n%s", msgs)
	}
}
