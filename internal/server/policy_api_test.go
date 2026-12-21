package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/projects"
)

// GET /projects/{name}/policy answers with the findings and whether a
// refusing check would refuse; an unknown project is 404 and a compose
// file that does not resolve is 502.
func TestPolicyAPI(t *testing.T) {
	e := newTestEnv(t)
	cookie := e.login(t)
	if _, err := e.api.Projects.Create(context.Background(), projects.CreateReq{Name: "app"}); err != nil {
		t.Fatal(err)
	}
	e.agent.Resolved["app"] = agent.ResolvedConfig{Services: map[string]agent.ResolvedService{
		"web": {Image: "nginx", Privileged: true}}}

	if rec := e.do(t, http.MethodGet, "/api/v1/projects/app/policy", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon = %d", rec.Code)
	}
	rec := e.do(t, http.MethodGet, "/api/v1/projects/app/policy", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("policy = %d: %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Project  string
		Blocking bool
		Findings []struct{ Service, Rule, Level, Key, Message string }
		Silenced []any
		Notes    []string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Project != "app" || !got.Blocking || len(got.Findings) != 1 || got.Findings[0].Key != "privileged:web" ||
		got.Findings[0].Level != "warning" || got.Silenced == nil || got.Notes == nil {
		t.Errorf("body = %s", rec.Body.String())
	}

	// A viewer, the lowest role, reads it too.
	hashViewer(t, e, context.Background())
	login := e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": "viewer@example.com", "password": "viewerpassword"})
	if login.Code != http.StatusNoContent {
		t.Fatalf("viewer login = %d", login.Code)
	}
	if rec := e.do(t, http.MethodGet, "/api/v1/projects/app/policy", nil, sessionCookie(t, login)); rec.Code != http.StatusOK {
		t.Errorf("viewer = %d: %s", rec.Code, rec.Body.String())
	}

	if rec := e.do(t, http.MethodGet, "/api/v1/projects/nope/policy", nil, cookie); rec.Code != http.StatusNotFound {
		t.Errorf("unknown project = %d", rec.Code)
	}
	e.agent.Fail = map[string]error{"compose.config": errors.New("services.web.image must be a string")}
	if rec := e.do(t, http.MethodGet, "/api/v1/projects/app/policy", nil, cookie); rec.Code != http.StatusBadGateway {
		t.Errorf("broken compose file = %d: %s", rec.Code, rec.Body.String())
	}
}
