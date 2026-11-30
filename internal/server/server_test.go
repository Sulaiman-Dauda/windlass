package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/windlass-dev/windlass/internal/agent/fake"
	"github.com/windlass-dev/windlass/internal/api"
	"github.com/windlass-dev/windlass/internal/attention"
	"github.com/windlass-dev/windlass/internal/audit"
	"github.com/windlass-dev/windlass/internal/auth"
	"github.com/windlass-dev/windlass/internal/backups"
	"github.com/windlass-dev/windlass/internal/cleanup"
	"github.com/windlass-dev/windlass/internal/config"
	"github.com/windlass-dev/windlass/internal/deploy"
	"github.com/windlass-dev/windlass/internal/events"
	"github.com/windlass-dev/windlass/internal/git"
	"github.com/windlass-dev/windlass/internal/jobs"
	"github.com/windlass-dev/windlass/internal/notify"
	"github.com/windlass-dev/windlass/internal/plugins"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/proxy"
	"github.com/windlass-dev/windlass/internal/registries"
	"github.com/windlass-dev/windlass/internal/secrets"
	"github.com/windlass-dev/windlass/internal/staging"
	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/migrations"
)

type testEnv struct {
	handler    http.Handler
	sqlDB      *sql.DB
	queries    *db.Queries
	agent      *fake.Fake
	api        *api.API
	setupToken string
}

// captureToken pulls the setup token out of the startup log line.
type captureHandler struct {
	slog.Handler
	token *string
}

func (h captureHandler) Handle(ctx context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "setup_token" {
			*h.token = a.Value.String()
		}
		return true
	})
	return h.Handler.Handle(ctx, r)
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()

	sqlDB, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	queries := db.New(sqlDB)

	var token string
	logger := slog.New(captureHandler{
		Handler: slog.NewTextHandler(io.Discard, nil),
		token:   &token,
	})

	box, err := secrets.New(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatalf("secrets.New: %v", err)
	}
	key := bytes.Repeat([]byte{7}, 32)
	authSvc, err := auth.NewService(context.Background(), queries, key, box, logger)
	if err != nil {
		t.Fatalf("auth.NewService: %v", err)
	}
	ag := fake.New()
	bus := events.NewBus()
	projectSvc := projects.New(queries, ag, box, bus, logger)
	gitSvc := git.New(queries, box, logger)
	runner := jobs.NewRunner(queries, logger)
	deploySvc := deploy.New(queries, ag, projectSvc, gitSvc, registries.New(queries, box, logger), runner, bus, logger)

	runnerCtx, stopRunner := context.WithCancel(context.Background())
	t.Cleanup(stopRunner)
	go func() { _ = runner.Run(runnerCtx) }()

	proxySvc := proxy.New(queries, ag, projectSvc, bus, logger)
	a := &api.API{
		Auth:       authSvc,
		Audit:      audit.New(queries, logger),
		Projects:   projectSvc,
		Deploy:     deploySvc,
		Proxy:      proxySvc,
		Staging:    staging.New(queries, ag, projectSvc, deploySvc, gitSvc, proxySvc, logger),
		Git:        gitSvc,
		Registries: registries.New(queries, box, logger),
		Backups:    backups.New(queries, ag, projectSvc, box, bus, logger),
		Plugins:    plugins.New(queries, dir, logger),
		Agent:      ag,
		Bus:        bus,
		Queries:    queries,
		Box:        box,
		Logger:     logger,
		// A stand-in, so the route coverage test sees /mcp; withMCP
		// mounts the real server.
		MCP:       http.NotFoundHandler(),
		Attention: attention.New(queries, ag, proxySvc, nil, logger),
		Cleanup:   cleanup.New(runnerCtx, queries, ag.Docker(), logger, nil),
		Notify:    notify.New(queries, box, logger),
	}
	h, err := New(config.Config{Addr: ":0", DataDir: dir}, logger, a)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return &testEnv{handler: h, sqlDB: sqlDB, queries: queries, agent: ag, api: a, setupToken: token}
}

// login creates the admin (if needed) and returns a session cookie.
func (e *testEnv) login(t *testing.T) *http.Cookie {
	t.Helper()
	if e.setupToken != "" {
		rec := e.do(t, http.MethodPost, "/api/v1/auth/setup", map[string]string{
			"token": e.setupToken, "email": "admin@example.com", "password": "supersecret123",
		})
		if rec.Code == http.StatusNoContent {
			e.setupToken = ""
			return sessionCookie(t, rec)
		}
	}
	rec := e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": "admin@example.com", "password": "supersecret123",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login failed: %d", rec.Code)
	}
	return sessionCookie(t, rec)
}

func (e *testEnv) do(t *testing.T, method, path string, body any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, reader)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.SessionCookie && c.Value != "" {
			return c
		}
	}
	t.Fatal("no session cookie in response")
	return nil
}

func TestHealth(t *testing.T) {
	e := newTestEnv(t)
	rec := e.do(t, http.MethodGet, "/api/v1/system/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Errorf("body = %s", rec.Body.String())
	}
	for name, want := range map[string]string{
		"Content-Security-Policy": "default-src 'self'",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
	} {
		if got := rec.Header().Get(name); !strings.Contains(got, want) {
			t.Errorf("%s = %q, want to contain %q", name, got, want)
		}
	}
}

// A login through the full router from a trusted proxy (loopback, the
// default WINDLASS_TRUSTED_PROXIES) that forwards X-Forwarded-Proto: https
// must get a Secure session cookie, because the api package reads the same
// context value the security-headers middleware uses for HSTS. The same
// request from an outside address must not: a direct client cannot claim
// TLS it does not have.
func TestLoginSecureCookieOnlyFromTrustedProxy(t *testing.T) {
	e := newTestEnv(t)
	if e.setupToken != "" {
		rec := e.do(t, http.MethodPost, "/api/v1/auth/setup", map[string]string{
			"token": e.setupToken, "email": "admin@example.com", "password": "supersecret123",
		})
		if rec.Code != http.StatusNoContent {
			t.Fatalf("setup failed: %d", rec.Code)
		}
		e.setupToken = ""
	}

	login := func(remoteAddr, proto string) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]string{
			"email": "admin@example.com", "password": "supersecret123",
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body))
		req.RemoteAddr = remoteAddr
		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
		}
		rec := httptest.NewRecorder()
		e.handler.ServeHTTP(rec, req)
		return rec
	}

	// Trusted proxy on loopback forwarding https: Secure cookie and HSTS.
	rec := login("127.0.0.1:4321", "https")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login from trusted proxy = %d, want 204", rec.Code)
	}
	if c := sessionCookie(t, rec); !c.Secure {
		t.Error("login via trusted proxy with X-Forwarded-Proto: https got a non-Secure session cookie")
	}
	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Error("login via trusted proxy with X-Forwarded-Proto: https got no HSTS")
	}

	// Outside (public) address sending the same header: no Secure, no HSTS.
	rec = login("203.0.113.9:4321", "https")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login from outside address = %d, want 204", rec.Code)
	}
	if c := sessionCookie(t, rec); c.Secure {
		t.Error("login from untrusted address with X-Forwarded-Proto: https got a Secure session cookie")
	}
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Error("login from untrusted address with X-Forwarded-Proto: https got HSTS")
	}
}

func TestSPAFallback(t *testing.T) {
	e := newTestEnv(t)
	for _, path := range []string{"/", "/projects/foo", "/settings"} {
		rec := e.do(t, http.MethodGet, path, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, rec.Code)
		}
		if !strings.Contains(strings.ToLower(rec.Body.String()), "<!doctype html>") {
			t.Errorf("GET %s did not return HTML", path)
		}
	}
}

// An API client that asks for a path the running version lacks must get a
// JSON error, not the panel's index.html with a 200.
func TestUnknownAPIPathIsJSONNotFound(t *testing.T) {
	e := newTestEnv(t)
	for _, tc := range []struct {
		method, path string
		status       int
		code         string
	}{
		{http.MethodGet, "/api/v1/no-such-endpoint", http.StatusNotFound, "not_found"},
		{http.MethodGet, "/api/v1/auth/no-such-endpoint", http.StatusNotFound, "not_found"},
		{http.MethodPost, "/api/v1/no-such-endpoint", http.StatusNotFound, "not_found"},
		{http.MethodGet, "/api/v2/system/health", http.StatusNotFound, "not_found"},
		{http.MethodGet, "/api", http.StatusNotFound, "not_found"},
		{http.MethodDelete, "/api/v1/system/health", http.StatusMethodNotAllowed, "method_not_allowed"},
	} {
		rec := e.do(t, tc.method, tc.path, nil)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`) {
			t.Errorf("%s %s = %d %s, want %d %s", tc.method, tc.path, rec.Code, rec.Body.String(), tc.status, tc.code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s %s Content-Type = %q", tc.method, tc.path, ct)
		}
	}
}

func TestSPACachePolicyRefreshesFrontendAfterUpdate(t *testing.T) {
	dist := fstest.MapFS{
		"index.html":             {Data: []byte(`<!doctype html><script src="/assets/index-abc123.js"></script>`)},
		"assets/index-abc123.js": {Data: []byte(`console.log("current")`)},
		"favicon.svg":            {Data: []byte(`<svg/>`)},
	}
	handler := spaHandler(dist)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	for _, path := range []string{"/", "/projects/foo"} {
		rec := get(path)
		if got := rec.Header().Get("Cache-Control"); got != "no-cache, no-store, must-revalidate" {
			t.Errorf("GET %s Cache-Control = %q", path, got)
		}
	}

	asset := get("/assets/index-abc123.js")
	if asset.Code != http.StatusOK {
		t.Fatalf("asset status = %d", asset.Code)
	}
	if got := asset.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("asset Cache-Control = %q", got)
	}
	if got := get("/favicon.svg").Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("favicon Cache-Control = %q", got)
	}

	missing := get("/assets/index-from-previous-release.js")
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing stale asset = %d, want 404", missing.Code)
	}
}

func TestFullAuthFlow(t *testing.T) {
	e := newTestEnv(t)

	// Fresh instance: needs setup, /auth/me is 401.
	rec := e.do(t, http.MethodGet, "/api/v1/auth/status", nil)
	if !strings.Contains(rec.Body.String(), `"needs_setup":true`) {
		t.Fatalf("status body = %s", rec.Body.String())
	}
	if rec := e.do(t, http.MethodGet, "/api/v1/auth/me", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("me before setup = %d, want 401", rec.Code)
	}

	// Wrong setup token is rejected.
	rec = e.do(t, http.MethodPost, "/api/v1/auth/setup", map[string]string{
		"token": "wrong", "email": "admin@example.com", "password": "supersecret123",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("setup with bad token = %d, want 403", rec.Code)
	}

	// Correct token claims the instance and signs in.
	rec = e.do(t, http.MethodPost, "/api/v1/auth/setup", map[string]string{
		"token": e.setupToken, "email": "admin@example.com", "password": "supersecret123",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("setup = %d: %s", rec.Code, rec.Body.String())
	}
	cookie := sessionCookie(t, rec)

	// Cookie works on /auth/me.
	rec = e.do(t, http.MethodGet, "/api/v1/auth/me", nil, cookie)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "admin@example.com") {
		t.Fatalf("me = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"role":"admin"`) {
		t.Errorf("first user is not admin: %s", rec.Body.String())
	}

	// Second setup attempt fails: instance is claimed.
	rec = e.do(t, http.MethodPost, "/api/v1/auth/setup", map[string]string{
		"token": e.setupToken, "email": "evil@example.com", "password": "supersecret123",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("second setup = %d, want 403", rec.Code)
	}

	// Login with wrong password fails.
	rec = e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": "admin@example.com", "password": "wrong",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login = %d, want 401", rec.Code)
	}

	// Login with correct password succeeds.
	rec = e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": "admin@example.com", "password": "supersecret123",
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("login = %d: %s", rec.Code, rec.Body.String())
	}
	cookie2 := sessionCookie(t, rec)

	// Logout revokes the session server-side.
	rec = e.do(t, http.MethodPost, "/api/v1/auth/logout", nil, cookie2)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout = %d", rec.Code)
	}
	rec = e.do(t, http.MethodGet, "/api/v1/auth/me", nil, cookie2)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("me after logout = %d, want 401 (session not revoked)", rec.Code)
	}
}

func TestAuditTrailWritten(t *testing.T) {
	e := newTestEnv(t)

	e.do(t, http.MethodPost, "/api/v1/auth/setup", map[string]string{
		"token": e.setupToken, "email": "admin@example.com", "password": "supersecret123",
	})
	e.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"email": "admin@example.com", "password": "wrong",
	})

	rows, err := e.queries.ListAudit(context.Background(), db.ListAuditParams{Limit: 10, Offset: 0})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	actions := map[string]bool{}
	for _, r := range rows {
		actions[r.Action] = true
	}
	for _, want := range []string{"auth.setup", "auth.login_failed"} {
		if !actions[want] {
			t.Errorf("audit action %q missing; got %v", want, actions)
		}
	}
}

func TestTamperedCookieRejected(t *testing.T) {
	e := newTestEnv(t)
	rec := e.do(t, http.MethodPost, "/api/v1/auth/setup", map[string]string{
		"token": e.setupToken, "email": "admin@example.com", "password": "supersecret123",
	})
	cookie := sessionCookie(t, rec)
	// Change a character in the middle of the signature, which always
	// changes its bytes; the last two could leave them as they were.
	sig := strings.LastIndexByte(cookie.Value, '.') + 10
	swap := byte('A')
	if cookie.Value[sig] == 'A' {
		swap = 'B'
	}
	cookie.Value = cookie.Value[:sig] + string(swap) + cookie.Value[sig+1:]

	rec = e.do(t, http.MethodGet, "/api/v1/auth/me", nil, cookie)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered cookie accepted: %d", rec.Code)
	}
}

func TestBackupVerifySettings(t *testing.T) {
	e := newTestEnv(t)
	cookie := e.login(t)
	if rec := e.do(t, http.MethodPost, "/api/v1/projects", map[string]string{"name": "shop"}, cookie); rec.Code >= 300 {
		t.Fatalf("create project = %d: %s", rec.Code, rec.Body.String())
	}
	put := func(body map[string]any) *httptest.ResponseRecorder {
		return e.do(t, http.MethodPut, "/api/v1/projects/shop/backups/schedule", body, cookie)
	}
	base := map[string]any{"interval": "daily", "destination": "local", "retention_count": 7, "enabled": true}
	get := func() string {
		rec := e.do(t, http.MethodGet, "/api/v1/projects/shop/backups/schedule", nil, cookie)
		var s struct{ Verify string }
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("schedule = %d: %s", rec.Code, rec.Body.String())
		}
		return s.Verify
	}
	if v := get(); v != "off" {
		t.Fatalf("default verify = %q", v)
	}
	withVerify := map[string]any{"verify": "weekly"}
	for k, v := range base {
		withVerify[k] = v
	}
	if rec := put(withVerify); rec.Code != http.StatusNoContent && rec.Code != http.StatusOK {
		t.Fatalf("put = %d: %s", rec.Code, rec.Body.String())
	}
	// A client that does not know about verify leaves it as it was.
	if rec := put(base); rec.Code >= 300 {
		t.Fatalf("put without verify = %d: %s", rec.Code, rec.Body.String())
	}
	if v := get(); v != "weekly" {
		t.Fatalf("verify after a put without it = %q, want weekly", v)
	}
	withVerify["verify"] = "daily"
	if rec := put(withVerify); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad verify = %d", rec.Code)
	}

	if rec := e.do(t, http.MethodPut, "/api/v1/system/backups/settings", map[string]int{"verify_memory_mb": 64}, cookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("memory below the minimum = %d", rec.Code)
	}
	if rec := e.do(t, http.MethodPut, "/api/v1/system/backups/settings", map[string]int{"verify_memory_mb": 1024}, cookie); rec.Code != http.StatusNoContent {
		t.Fatalf("set memory = %d: %s", rec.Code, rec.Body.String())
	}
	rec := e.do(t, http.MethodGet, "/api/v1/system/backups/settings", nil, cookie)
	if !strings.Contains(rec.Body.String(), `"settings":{"verify_memory_mb":1024}`) {
		t.Fatalf("settings = %s", rec.Body.String())
	}
}
