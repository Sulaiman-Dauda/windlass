package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
)

// Deleting a credential must log its host out. Saving one logs the host in, so
// without the logout a removed (possibly leaked) token keeps working for the
// next `docker compose pull`.
func TestDeletingARegistryCredentialLogsTheHostOut(t *testing.T) {
	e := newTestEnv(t)
	cookie := e.login(t)

	rec := e.do(t, http.MethodPut, "/api/v1/registries/", map[string]string{
		"host": "ghcr.io", "username": "deploy-bot", "secret": "tok",
	}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("save = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := e.agent.RegistryLogins["ghcr.io"]; !ok {
		t.Fatal("saving the credential did not log ghcr.io in")
	}

	rec = e.do(t, http.MethodGet, "/api/v1/registries/", nil, cookie)
	var creds []struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &creds); err != nil || len(creds) != 1 {
		t.Fatalf("list = %s (err %v)", rec.Body.String(), err)
	}

	rec = e.do(t, http.MethodDelete, "/api/v1/registries/"+strconv.FormatInt(creds[0].ID, 10), nil, cookie)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body.String())
	}
	if _, ok := e.agent.RegistryLogins["ghcr.io"]; ok {
		t.Error("host still logged in to ghcr.io after its credential was deleted")
	}
}
