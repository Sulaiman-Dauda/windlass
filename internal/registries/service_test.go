package registries

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/windlass-dev/windlass/migrations"

	"github.com/windlass-dev/windlass/internal/secrets"
	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
)

func testService(t *testing.T) *Service {
	t.Helper()
	dir := t.TempDir()
	conn, err := store.Open(filepath.Join(dir, "w.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := store.Migrate(conn, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	box, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatalf("secrets: %v", err)
	}
	return New(db.New(conn), box, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// recordingDocker stands in for the host, so a test never needs a real daemon
// or a real token.
type recordingDocker struct {
	logins     []login
	logouts    []string
	fail       error
	logoutFail error
}

type blockingLoginDocker struct {
	loginStarted chan struct{}
	releaseLogin chan struct{}
	loginDone    chan struct{}
}

func (d *blockingLoginDocker) RegistryLogin(context.Context, string, string, string) error {
	close(d.loginStarted)
	<-d.releaseLogin
	close(d.loginDone)
	return nil
}

func (d *blockingLoginDocker) RegistryLogout(context.Context, string) error {
	select {
	case <-d.loginDone:
		return nil
	default:
		return errors.New("logout raced with registry login")
	}
}

type login struct{ host, username, secret string }

func (r *recordingDocker) RegistryLogin(_ context.Context, host, username, secret string) error {
	if r.fail != nil {
		return r.fail
	}
	r.logins = append(r.logins, login{host, username, secret})
	return nil
}

func (r *recordingDocker) RegistryLogout(_ context.Context, host string) error {
	if r.logoutFail != nil {
		return r.logoutFail
	}
	r.logouts = append(r.logouts, host)
	return nil
}

func TestNormaliseHost(t *testing.T) {
	// All the ways somebody types the same registry. Storing these as separate
	// rows would leave two of them never applied while the panel lists three.
	for _, tc := range []struct{ in, want string }{
		{"ghcr.io", "ghcr.io"},
		{"GHCR.IO", "ghcr.io"},
		{"https://ghcr.io/", "ghcr.io"},
		{"ghcr.io/example-org", "ghcr.io"},
		{"  ghcr.io  ", "ghcr.io"},
	} {
		if got := NormaliseHost(tc.in); got != tc.want {
			t.Errorf("NormaliseHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRegistryOf(t *testing.T) {
	for _, tc := range []struct{ image, want string }{
		{"ghcr.io/example-org/app:latest", "ghcr.io"},
		{"registry.gitlab.com/group/app", "registry.gitlab.com"},
		{"localhost:5000/app:1", "localhost:5000"},
		// Docker Hub, which needs no login for a public image.
		{"postgres:18-alpine", ""},
		{"example/app:latest", ""},
		{"", ""},
	} {
		if got := RegistryOf(tc.image); got != tc.want {
			t.Errorf("RegistryOf(%q) = %q, want %q", tc.image, got, tc.want)
		}
	}
}

func TestUpsertRequiresEverything(t *testing.T) {
	s := testService(t)
	for _, tc := range []struct{ host, user, secret string }{
		{"", "u", "p"},
		{"ghcr.io", "", "p"},
		{"ghcr.io", "u", ""},
	} {
		if _, err := s.Upsert(context.Background(), tc.host, tc.user, tc.secret); err == nil {
			t.Errorf("Upsert(%q,%q,...) accepted an incomplete credential", tc.host, tc.user)
		}
	}
}

func TestUpsertReplacesRatherThanDuplicating(t *testing.T) {
	s := testService(t)
	ctx := context.Background()

	if _, err := s.Upsert(ctx, "ghcr.io", "old-user", "old-token"); err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if _, err := s.Upsert(ctx, "https://ghcr.io/owner", "new-user", "new-token"); err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	creds, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(creds) != 1 {
		t.Fatalf("got %d credentials, want 1", len(creds))
	}
	if creds[0].Username != "new-user" {
		t.Errorf("username = %q, want new-user", creds[0].Username)
	}
}

// The secret must never come back out through the API shape.
func TestListNeverReturnsTheSecret(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	if _, err := s.Upsert(ctx, "ghcr.io", "u", "super-secret-token"); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	creds, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(creds) != 1 {
		t.Fatalf("got %d credentials, want 1", len(creds))
	}
	// Credential has no secret field at all; this asserts it stays that way.
	if creds[0].Host != "ghcr.io" || creds[0].Username != "u" {
		t.Errorf("unexpected credential %+v", creds[0])
	}
}

// Apply is what keeps docs/life-without-the-panel true: it logs the *host* in,
// so a plain `docker compose pull` works with Windlass stopped.
func TestApplyLogsTheHostIn(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	if _, err := s.Upsert(ctx, "ghcr.io", "deploy-bot", "tok"); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	docker := &recordingDocker{}
	if err := s.Apply(ctx, docker); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(docker.logins) != 1 {
		t.Fatalf("got %d logins, want 1", len(docker.logins))
	}
	got := docker.logins[0]
	if got.host != "ghcr.io" || got.username != "deploy-bot" || got.secret != "tok" {
		t.Errorf("logged in as %+v", got)
	}

	// And it records that the credential actually worked, so the panel can say
	// so rather than only that somebody typed one in.
	creds, _ := s.List(ctx)
	if creds[0].VerifiedAt == "" {
		t.Error("a successful login did not record verified_at")
	}
}

func TestApplyReportsAFailedLogin(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	if _, err := s.Upsert(ctx, "ghcr.io", "u", "bad"); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	docker := &recordingDocker{fail: errors.New("unauthorized")}
	err := s.Apply(ctx, docker)
	if err == nil {
		t.Fatal("a failed login was reported as success")
	}
	// The registry's own words, not "exit status 1".
	if got := err.Error(); got == "" || !contains(got, "unauthorized") || !contains(got, "ghcr.io") {
		t.Errorf("error %q does not say which registry failed or why", got)
	}

	creds, _ := s.List(ctx)
	if creds[0].VerifiedAt != "" {
		t.Error("a failed login was recorded as verified")
	}
}

// With nothing configured, Apply must be a no-op rather than an error: that is
// every installation before anybody adds a credential, and it must not turn
// deployments of public images into failures.
func TestApplyDoesNothingWhenNothingIsConfigured(t *testing.T) {
	s := testService(t)
	docker := &recordingDocker{}
	if err := s.Apply(context.Background(), docker); err != nil {
		t.Fatalf("apply with no credentials: %v", err)
	}
	if len(docker.logins) != 0 {
		t.Errorf("logged in %d times with nothing configured", len(docker.logins))
	}
}

func TestRemoveKeepsCredentialWhenLogoutFails(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	credential, err := s.Upsert(ctx, "ghcr.io", "deploy-bot", "token")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := s.q.MarkRegistryVerified(ctx, "ghcr.io"); err != nil {
		t.Fatal(err)
	}

	docker := &recordingDocker{logoutFail: errors.New("credential helper could not erase credentials")}
	if err := s.Remove(ctx, credential.ID, docker); err == nil {
		t.Fatal("remove succeeded even though logout failed")
	}

	creds, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(creds) != 1 || creds[0].ID != credential.ID {
		t.Fatalf("credential was deleted despite logout failure: %+v", creds)
	}
}

func TestRemoveWaitsForConcurrentApply(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	credential, err := s.Upsert(ctx, "ghcr.io", "deploy-bot", "token")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}

	docker := &blockingLoginDocker{
		loginStarted: make(chan struct{}),
		releaseLogin: make(chan struct{}),
		loginDone:    make(chan struct{}),
	}
	released := false
	defer func() {
		if !released {
			close(docker.releaseLogin)
		}
	}()
	applyDone := make(chan error, 1)
	go func() { applyDone <- s.Apply(ctx, docker) }()
	<-docker.loginStarted

	removeStarted := make(chan struct{})
	removeDone := make(chan error, 1)
	go func() {
		close(removeStarted)
		removeDone <- s.Remove(ctx, credential.ID, docker)
	}()
	<-removeStarted

	removeFinishedEarly := false
	var removeErr error
	select {
	case removeErr = <-removeDone:
		removeFinishedEarly = true
	case <-time.After(25 * time.Millisecond):
	}

	close(docker.releaseLogin)
	released = true
	if err := <-applyDone; err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !removeFinishedEarly {
		removeErr = <-removeDone
	}
	if removeFinishedEarly {
		t.Fatalf("Remove ran while Apply was logging in: %v", removeErr)
	}
	if removeErr != nil {
		t.Fatalf("remove: %v", removeErr)
	}

	creds, err := s.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(creds) != 0 {
		t.Fatalf("credential remained after logout: %+v", creds)
	}
}

func TestMissingNamesOnlyRegistriesThatNeedOne(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	if _, err := s.Upsert(ctx, "ghcr.io", "u", "t"); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	missing, err := s.Missing(ctx, []string{
		"ghcr.io/owner/app:latest",      // configured
		"postgres:18-alpine",            // Docker Hub, public, needs nothing
		"registry.gitlab.com/g/app:1",   // not configured
		"registry.gitlab.com/g/other:2", // same host, reported once
	})
	if err != nil {
		t.Fatalf("missing: %v", err)
	}
	if len(missing) != 1 || missing[0] != "registry.gitlab.com" {
		t.Errorf("missing = %v, want [registry.gitlab.com]", missing)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle ||
		len(needle) == 0 || indexOf(haystack, needle) >= 0)
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

// FillFrom is what makes connecting a repository enough to pull its images.
func TestFillFromStoresAndSignsIn(t *testing.T) {
	s := testService(t)
	docker := &recordingDocker{}

	if err := s.FillFrom(context.Background(), "ghcr.io", "deploy-bot", "gh-token", docker); err != nil {
		t.Fatalf("fill: %v", err)
	}

	creds, _ := s.List(context.Background())
	if len(creds) != 1 || creds[0].Username != "deploy-bot" {
		t.Fatalf("credential not stored: %+v", creds)
	}
	if creds[0].VerifiedAt == "" {
		t.Error("a successful sign-in was not recorded")
	}
	if len(docker.logins) != 1 {
		t.Errorf("host not signed in: %v", docker.logins)
	}
}

// A connection token usually carries repo and not read:packages. The credential
// is still stored so the screen can show "never signed in", which somebody can
// act on; storing nothing looks like the feature never ran.
func TestFillFromKeepsACredentialThatCannotSignIn(t *testing.T) {
	s := testService(t)
	docker := &recordingDocker{fail: errors.New("denied: read:packages scope required")}

	if err := s.FillFrom(context.Background(), "ghcr.io", "deploy-bot", "repo-only", docker); err != nil {
		t.Fatalf("fill must not fail the connection: %v", err)
	}

	creds, _ := s.List(context.Background())
	if len(creds) != 1 {
		t.Fatalf("credential was not stored: %+v", creds)
	}
	if creds[0].VerifiedAt != "" {
		t.Error("a failed sign-in was recorded as verified")
	}
}

// The rule that stops a convenience becoming an outage: a derived token with the
// wrong scope must never replace one somebody set by hand that works.
func TestFillFromWillNotClobberAWorkingCredential(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	docker := &recordingDocker{}

	if _, err := s.Upsert(ctx, "ghcr.io", "deliberate", "good-token"); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := s.Apply(ctx, docker); err != nil {
		t.Fatalf("apply: %v", err)
	}

	if err := s.FillFrom(ctx, "ghcr.io", "derived", "repo-only", docker); err != nil {
		t.Fatalf("fill: %v", err)
	}

	creds, _ := s.List(ctx)
	if creds[0].Username != "deliberate" {
		t.Errorf("a working credential was replaced by a derived one: %+v", creds[0])
	}
}

// One that never worked is fair game: it is not protecting anything.
func TestFillFromReplacesACredentialThatNeverWorked(t *testing.T) {
	s := testService(t)
	ctx := context.Background()

	if _, err := s.Upsert(ctx, "ghcr.io", "stale", "old"); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if err := s.FillFrom(ctx, "ghcr.io", "fresh", "new", &recordingDocker{}); err != nil {
		t.Fatalf("fill: %v", err)
	}

	creds, _ := s.List(ctx)
	if creds[0].Username != "fresh" {
		t.Errorf("username = %q, want fresh", creds[0].Username)
	}
}

// A credential that never signed in left no login of Windlass's on the host,
// so deleting it must not log out whatever login is there, such as an
// operator's own.
func TestRemoveOfANeverVerifiedCredentialLeavesTheHostLogin(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	credential, err := s.Upsert(ctx, "ghcr.io", "deploy-bot", "token")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	docker := &recordingDocker{}
	if err := s.Remove(ctx, credential.ID, docker); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if len(docker.logouts) != 0 {
		t.Fatalf("logged out %v for a credential that never signed in", docker.logouts)
	}
	if creds, err := s.List(ctx); err != nil || len(creds) != 0 {
		t.Fatalf("credentials after remove = %+v, %v; want none", creds, err)
	}
}

// cancellingDocker signs in, then cancels the request, as a client that
// disconnects just after the login returns.
type cancellingDocker struct {
	recordingDocker
	cancel context.CancelFunc
}

func (c *cancellingDocker) RegistryLogin(ctx context.Context, host, username, secret string) error {
	c.cancel()
	return nil
}

// A login that happened is recorded even when the request is cancelled right
// after it. Otherwise the row reads as never signed in, and Remove would
// delete it without logging the host out.
func TestApplyRecordsALoginAfterTheRequestIsCancelled(t *testing.T) {
	s := testService(t)
	if _, err := s.Upsert(context.Background(), "ghcr.io", "deploy-bot", "tok"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	_ = s.Apply(ctx, &cancellingDocker{cancel: cancel})
	creds, err := s.List(context.Background())
	if err != nil || len(creds) != 1 || creds[0].VerifiedAt == "" {
		t.Fatalf("credentials = %+v, %v; want the login recorded", creds, err)
	}
}
