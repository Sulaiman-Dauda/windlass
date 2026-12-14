package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/windlass-dev/windlass/internal/audit"
	"github.com/windlass-dev/windlass/internal/auth"
	"github.com/windlass-dev/windlass/internal/secrets"
	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/migrations"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newCookieTestAPI(t *testing.T) *API {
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
	box, err := secrets.New(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	authSvc, err := auth.NewService(context.Background(), q, bytes.Repeat([]byte{7}, 32), box, logger)
	if err != nil {
		t.Fatal(err)
	}
	return &API{
		Auth:    authSvc,
		Audit:   audit.New(q, logger),
		Queries: q,
		Box:     box,
		Logger:  logger,
	}
}

func TestOAuthTOTPRefusesQuotedCookie(t *testing.T) {
	a := newCookieTestAPI(t)
	ctx := context.Background()
	user, err := a.Queries.CreateUser(ctx, db.CreateUserParams{Email: "a@example.com", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := a.Auth.BeginPendingTOTP(user)
	if err != nil {
		t.Fatal(err)
	}

	for name, cookie := range map[string]string{
		"plain":  oauthTOTPCookie + "=" + ticket,
		"quoted": oauthTOTPCookie + `="` + ticket + `"`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/oauth/totp", strings.NewReader(`{"code":""}`))
		req.Header.Set("Cookie", cookie)
		rec := httptest.NewRecorder()
		a.handleOAuthTOTP(rec, req)

		if name == "plain" {
			if rec.Code != http.StatusNoContent {
				t.Fatalf("plain cookie: status = %d, want %d (body=%s)", rec.Code, http.StatusNoContent, rec.Body.String())
			}
			continue
		}
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("quoted cookie: status = %d, want %d", rec.Code, http.StatusUnauthorized)
		}
		var body apiError
		if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
			t.Fatalf("quoted cookie: decode error: %v", err)
		}
		if body.Error.Code != "totp_expired" {
			t.Fatalf("quoted cookie: error code = %q, want %q", body.Error.Code, "totp_expired")
		}
	}
}

func TestOAuthCallbackRefusesQuotedStateCookie(t *testing.T) {
	a := newCookieTestAPI(t)
	ctx := context.Background()
	if err := a.saveOAuthConfig(ctx, "unknown", auth.OAuthProviderConfig{
		ClientID: "cid", ClientSecret: "csecret",
	}); err != nil {
		t.Fatal(err)
	}

	const state = "state-token-123"
	for name, tc := range map[string]struct {
		cookie string
		want   string
	}{
		"plain":  {cookie: oauthStateCookie + "=" + state, want: "/?oauth_error=exchange_failed"},
		"quoted": {cookie: oauthStateCookie + `="` + state + `"`, want: "/?oauth_error=state_mismatch"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oauth/unknown/callback?state="+state, nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("provider", "unknown")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		req.Header.Set("Cookie", tc.cookie)

		rec := httptest.NewRecorder()
		a.handleOAuthCallback(rec, req)

		if rec.Code != http.StatusFound {
			t.Fatalf("%s cookie: status = %d, want %d", name, rec.Code, http.StatusFound)
		}
		if got := rec.Header().Get("Location"); got != tc.want {
			t.Errorf("%s cookie: Location = %q, want %q", name, got, tc.want)
		}
	}
}

func TestGitConnectCallbackRefusesQuotedStateCookie(t *testing.T) {
	a := newCookieTestAPI(t)
	ctx := context.Background()
	if err := a.saveOAuthConfig(ctx, "github", auth.OAuthProviderConfig{
		ClientID: "cid", ClientSecret: "csecret",
	}); err != nil {
		t.Fatal(err)
	}

	origTransport := http.DefaultClient.Transport
	http.DefaultClient.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(strings.NewReader(`{}`)),
			Header:     make(http.Header),
		}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = origTransport })

	const state = "git-state-123"
	for name, tc := range map[string]struct {
		cookie string
		want   string
	}{
		"plain":  {cookie: oauthStateCookie + "=" + state, want: "/settings/git?git_error=exchange_failed"},
		"quoted": {cookie: oauthStateCookie + `="` + state + `"`, want: "/settings/git?git_error=state_mismatch"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oauth/github/callback/git?state="+state+"&code=abc", nil)
		req.Header.Set("Cookie", tc.cookie)

		rec := httptest.NewRecorder()
		a.handleGitConnectCallback(rec, req)

		if rec.Code != http.StatusFound {
			t.Fatalf("%s cookie: status = %d, want %d", name, rec.Code, http.StatusFound)
		}
		if got := rec.Header().Get("Location"); got != tc.want {
			t.Errorf("%s cookie: Location = %q, want %q", name, got, tc.want)
		}
	}
}

func TestGitHubAppCallbackRefusesQuotedStateCookie(t *testing.T) {
	a := newCookieTestAPI(t)
	const state = "ghapp-state-123"
	for name, tc := range map[string]struct {
		cookie string
		want   string
	}{
		"plain":  {cookie: ghAppStateCookie + "=" + state, want: "/settings/auth?github_app_error=missing_code"},
		"quoted": {cookie: ghAppStateCookie + `="` + state + `"`, want: "/settings/auth?github_app_error=state_mismatch"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/github-app/callback?state="+state, nil)
		req.Header.Set("Cookie", tc.cookie)

		rec := httptest.NewRecorder()
		a.handleGitHubAppCallback(rec, req)

		if rec.Code != http.StatusFound {
			t.Fatalf("%s cookie: status = %d, want %d", name, rec.Code, http.StatusFound)
		}
		if got := rec.Header().Get("Location"); got != tc.want {
			t.Errorf("%s cookie: Location = %q, want %q", name, got, tc.want)
		}
	}
}
