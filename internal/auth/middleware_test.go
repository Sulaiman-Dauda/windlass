package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/windlass-dev/windlass/internal/store/db"
)

// Go strips the quotes from a double-quoted cookie value, so a quoted session
// token would otherwise authenticate. The browser never sends one, so it is
// refused.
func TestMiddlewareRefusesAQuotedSessionCookie(t *testing.T) {
	ctx := context.Background()
	s, q := newTokenTestService(t)
	user, err := q.CreateUser(ctx, db.CreateUserParams{Email: "a@example.com", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.StartSessionFor(ctx, user, "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	for name, cookie := range map[string]string{
		"plain":  SessionCookie + "=" + token,
		"quoted": SessionCookie + `="` + token + `"`,
	} {
		var signedIn bool
		h := Middleware(s)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, signedIn = UserFrom(r.Context())
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.Header.Set("Cookie", cookie)
		h.ServeHTTP(httptest.NewRecorder(), req)
		if want := name == "plain"; signedIn != want {
			t.Errorf("%s cookie: signed in = %v, want %v", name, signedIn, want)
		}
	}
}
