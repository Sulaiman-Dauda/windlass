package api

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"

	"github.com/windlass-dev/windlass/internal/auth"
	"github.com/windlass-dev/windlass/internal/store/db"
)

type userDTO struct {
	ID    int64  `json:"id"`
	Email string `json:"email"`
	Role  string `json:"role"`
}

func toUserDTO(u db.User) userDTO {
	return userDTO{ID: u.ID, Email: u.Email, Role: u.Role}
}

type authStatusResponse struct {
	NeedsSetup    bool     `json:"needs_setup"`
	Authenticated bool     `json:"authenticated"`
	User          *userDTO `json:"user,omitempty"`
}

func (a *API) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	needsSetup, err := a.Auth.NeedsSetup(r.Context())
	if err != nil {
		a.Logger.Error("auth status", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to read auth state")
		return
	}
	resp := authStatusResponse{NeedsSetup: needsSetup}
	if user, ok := auth.UserFrom(r.Context()); ok {
		resp.Authenticated = true
		dto := toUserDTO(user)
		resp.User = &dto
	}
	writeJSON(w, http.StatusOK, resp)
}

type setupRequest struct {
	Token    string `json:"token"`
	Email    string `json:"email"`
	Password string `json:"password"`
}

func (a *API) handleSetup(w http.ResponseWriter, r *http.Request) {
	var req setupRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	req.Email = strings.TrimSpace(req.Email)
	if req.Email == "" || !strings.Contains(req.Email, "@") {
		writeError(w, http.StatusBadRequest, "bad_request", "valid email required")
		return
	}

	cookie, user, err := a.Auth.Setup(r.Context(), strings.TrimSpace(req.Token), req.Email, req.Password, remoteIP(r), r.UserAgent())
	switch {
	case errors.Is(err, auth.ErrSetupComplete):
		writeError(w, http.StatusForbidden, "setup_complete", "instance is already set up")
		return
	case errors.Is(err, auth.ErrSetupToken):
		a.Audit.Write(r.Context(), 0, "auth.setup_failed", "", "", remoteIP(r), nil)
		writeError(w, http.StatusForbidden, "invalid_token", "invalid setup token")
		return
	case errors.Is(err, auth.ErrHashBusy):
		writeError(w, http.StatusServiceUnavailable, "busy", "too many password checks at once, try again in a moment")
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}

	a.Audit.Write(r.Context(), user.ID, "auth.setup", "user", user.Email, remoteIP(r), nil)
	setSessionCookie(w, r, cookie)
	w.WriteHeader(http.StatusNoContent)
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	TOTPCode string `json:"totp_code,omitempty"`
}

func (a *API) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}

	cookie, user, err := a.Auth.Login(r.Context(), strings.TrimSpace(req.Email), req.Password, strings.TrimSpace(req.TOTPCode), remoteIP(r), r.UserAgent())
	switch {
	case errors.Is(err, auth.ErrTOTPRequired):
		writeError(w, http.StatusUnauthorized, "totp_required", "enter your authenticator code")
		return
	case errors.Is(err, auth.ErrTOTPInvalid):
		a.Audit.Write(r.Context(), 0, "auth.totp_failed", "user", req.Email, remoteIP(r), nil)
		writeError(w, http.StatusUnauthorized, "totp_invalid", "invalid authenticator code")
		return
	case errors.Is(err, auth.ErrInvalidCredentials):
		a.Audit.Write(r.Context(), 0, "auth.login_failed", "user", req.Email, remoteIP(r), nil)
		writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	case errors.Is(err, auth.ErrHashBusy):
		writeError(w, http.StatusServiceUnavailable, "busy", "too many sign-ins at once, try again in a moment")
		return
	case err != nil:
		a.Logger.Error("login", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "login failed")
		return
	}

	a.Audit.Write(r.Context(), user.ID, "auth.login", "user", user.Email, remoteIP(r), nil)
	setSessionCookie(w, r, cookie)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) handleLogout(w http.ResponseWriter, r *http.Request) {
	if claims, ok := auth.ClaimsFrom(r.Context()); ok {
		if err := a.Auth.Logout(r.Context(), claims.SessionID); err != nil {
			a.Logger.Error("logout", "error", err)
		}
		if user, ok := auth.UserFrom(r.Context()); ok {
			a.Audit.Write(r.Context(), user.ID, "auth.logout", "user", user.Email, remoteIP(r), nil)
		}
	}
	clearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) handleMe(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	dto := toUserDTO(user)
	writeJSON(w, http.StatusOK, map[string]any{
		"id": dto.ID, "email": dto.Email, "role": dto.Role,
		"totp_enabled": user.TotpEnabled != 0,
		// OAuth-only accounts have no password; the UI uses this to decide
		// whether destructive actions can ask for one.
		"has_password": user.PasswordHash.Valid,
	})
}

// ---------------------------------------------------------------------------
// TOTP enrollment (self-service)

func (a *API) handleTOTPSetup(w http.ResponseWriter, r *http.Request) {
	user, _ := auth.UserFrom(r.Context())
	secret, url, err := a.Auth.BeginTOTPEnrollment(r.Context(), user)
	if errors.Is(err, auth.ErrTOTPEnabled) {
		writeError(w, http.StatusConflict, "totp_enabled", err.Error())
		return
	}
	if err != nil {
		a.internalError(w, "totp setup", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"secret": secret, "otpauth_url": url})
}

func (a *API) handleTOTPVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	user, _ := auth.UserFrom(r.Context())
	if err := a.Auth.VerifyTOTPEnrollment(r.Context(), user, strings.TrimSpace(req.Code)); err != nil {
		writeError(w, http.StatusBadRequest, "totp_invalid", err.Error())
		return
	}
	a.Audit.Write(r.Context(), user.ID, "auth.totp_enabled", "user", user.Email, remoteIP(r), nil)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) handleTOTPDisable(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	user, _ := auth.UserFrom(r.Context())
	err := a.Auth.DisableTOTP(r.Context(), user, strings.TrimSpace(req.Code))
	if errors.Is(err, auth.ErrTOTPInvalid) {
		a.Audit.Write(r.Context(), user.ID, "auth.totp_failed", "user", user.Email, remoteIP(r), nil)
		writeError(w, http.StatusBadRequest, "totp_invalid", "invalid authenticator code")
		return
	}
	if err != nil {
		a.internalError(w, "totp disable", err)
		return
	}
	a.Audit.Write(r.Context(), user.ID, "auth.totp_disabled", "user", user.Email, remoteIP(r), nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleOAuthTOTP finishes a provider sign-in for an account with two-factor
// on. The callback left a ticket cookie instead of a session; the code turns
// it into one.
func (a *API) handleOAuthTOTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return
	}
	ticket, ok := unquotedCookie(r, oauthTOTPCookie)
	if !ok {
		writeError(w, http.StatusUnauthorized, "totp_expired", "sign in again")
		return
	}
	cookie, user, err := a.Auth.CompletePendingTOTP(r.Context(), ticket, strings.TrimSpace(req.Code), remoteIP(r), r.UserAgent())
	switch {
	case errors.Is(err, auth.ErrTOTPRequired):
		writeError(w, http.StatusUnauthorized, "totp_required", "enter your authenticator code")
		return
	case errors.Is(err, auth.ErrTOTPInvalid):
		a.Audit.Write(r.Context(), user.ID, "auth.totp_failed", "user", user.Email, remoteIP(r), map[string]string{"via": "oauth"})
		writeError(w, http.StatusUnauthorized, "totp_invalid", "invalid authenticator code")
		return
	case errors.Is(err, auth.ErrNotAuthenticated):
		clearOAuthTOTPCookie(w, r)
		writeError(w, http.StatusUnauthorized, "totp_expired", "sign in again")
		return
	case err != nil:
		a.internalError(w, "oauth totp", err)
		return
	}
	clearOAuthTOTPCookie(w, r)
	a.Audit.Write(r.Context(), user.ID, "auth.oauth_login", "user", user.Email, remoteIP(r),
		map[string]string{"totp": "true"})
	setSessionCookie(w, r, cookie)
	w.WriteHeader(http.StatusNoContent)
}

func clearOAuthTOTPCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: Secure follows the request, as on every cookie here
		Name: oauthTOTPCookie, Value: "", Path: "/api/v1/auth/oauth",
		MaxAge: -1, HttpOnly: true, Secure: isTLS(r), SameSite: http.SameSiteLaxMode,
	})
}

// ---------------------------------------------------------------------------

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(auth.SessionTTL().Seconds()),
		HttpOnly: true,
		Secure:   isTLS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     auth.SessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isTLS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

// unquotedCookie returns the named cookie's value when present, non-empty, and
// not quoted. Go strips the quotes from a double-quoted value; the browser
// never sends one, so a quoted cookie is treated as missing.
func unquotedCookie(r *http.Request, name string) (string, bool) {
	c, err := r.Cookie(name)
	if err != nil || c.Quoted || c.Value == "" {
		return "", false
	}
	return c.Value, true
}

// isTLS reports whether the client reached Windlass over HTTPS, directly or
// through a trusted proxy. It never reads X-Forwarded-Proto itself.
func isTLS(r *http.Request) bool {
	return ForwardedProto(r)
}

// remoteIP is the client's address without a port. The server's
// trustedRealIP middleware may already have replaced RemoteAddr with a bare
// address taken from a trusted proxy's headers, and a bare IPv6 address is
// all colons, so the port is only cut when there is one.
func remoteIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.Trim(r.RemoteAddr, "[]")
}
