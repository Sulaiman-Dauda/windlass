package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/armor"
)

func TestBackupEncryptionAPI(t *testing.T) {
	e := newTestEnv(t)
	cookie := e.login(t)
	e.prepareDeployableProject(t, cookie, "app")
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	pub := id.Recipient().String()

	rec := e.do(t, http.MethodGet, "/api/v1/system/backups/encryption", nil, cookie)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"recipients":[]}` {
		t.Fatalf("initial = %d %s", rec.Code, rec.Body.String())
	}

	// A token, even an admin one, cannot change the keys; nor can a viewer.
	tok := e.createToken(t, cookie, map[string]any{"name": "a", "scope": "admin"})
	if rec := e.doBearer(t, http.MethodPost, "/api/v1/system/backups/encryption/check", tok.Token,
		map[string]any{"recipients": []string{pub}}); rec.Code != http.StatusForbidden {
		t.Errorf("token check = %d", rec.Code)
	}
	if rec := e.doBearer(t, http.MethodDelete, "/api/v1/system/backups/encryption", tok.Token, nil); rec.Code != http.StatusForbidden {
		t.Errorf("token delete = %d", rec.Code)
	}
	viewer := e.viewerCookie(t, cookie)
	if rec := e.do(t, http.MethodPost, "/api/v1/system/backups/encryption/check",
		map[string]any{"recipients": []string{pub}}, viewer); rec.Code != http.StatusForbidden {
		t.Errorf("viewer check = %d", rec.Code)
	}

	if rec := e.do(t, http.MethodPost, "/api/v1/system/backups/encryption/check",
		map[string]any{"recipients": []string{id.String()}}, cookie); rec.Code != http.StatusBadRequest ||
		strings.Contains(rec.Body.String(), id.String()) {
		t.Fatalf("secret key as recipient = %d %s", rec.Code, rec.Body.String())
	}

	rec = e.do(t, http.MethodPost, "/api/v1/system/backups/encryption/check",
		map[string]any{"recipients": []string{pub}}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("check = %d %s", rec.Code, rec.Body.String())
	}
	var started struct {
		Challenges []struct{ Recipient, Challenge string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || len(started.Challenges) != 1 {
		t.Fatalf("challenges = %s, %v", rec.Body.String(), err)
	}
	r, err := age.Decrypt(armor.NewReader(strings.NewReader(started.Challenges[0].Challenge)), id)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := io.ReadAll(r)
	if rec := e.do(t, http.MethodPut, "/api/v1/system/backups/encryption",
		map[string]any{"codes": []string{"nope"}}, cookie); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong code = %d", rec.Code)
	}
	if rec := e.do(t, http.MethodPut, "/api/v1/system/backups/encryption",
		map[string]any{"codes": []string{string(code)}}, cookie); rec.Code != http.StatusOK {
		t.Fatalf("finish = %d %s", rec.Code, rec.Body.String())
	}

	// New backups are encrypted, and say so.
	rec = e.do(t, http.MethodPost, "/api/v1/projects/app/backups", nil, cookie)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"encrypted_to":["`+pub+`"]`) {
		t.Fatalf("backup = %d %s", rec.Code, rec.Body.String())
	}

	// Restore needs the key; the wrong one is a 400 that does not echo it.
	other, _ := age.GenerateX25519Identity()
	rec = e.do(t, http.MethodPost, "/api/v1/projects/app/backups/1/restore", nil, cookie)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "encrypted") {
		t.Fatalf("restore without key = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(t, http.MethodPost, "/api/v1/projects/app/backups/1/restore", map[string]any{"identity": other.String()}, cookie)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), other.String()) {
		t.Fatalf("restore with the wrong key = %d %s", rec.Code, rec.Body.String())
	}
	rec = e.do(t, http.MethodPost, "/api/v1/projects/app/backups/1/restore", map[string]any{"identity": id.String()}, cookie)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("restore with the key = %d %s", rec.Code, rec.Body.String())
	}

	if rec := e.do(t, http.MethodDelete, "/api/v1/system/backups/encryption", nil, cookie); rec.Code != http.StatusNoContent {
		t.Fatalf("turn off = %d", rec.Code)
	}
	rec = e.do(t, http.MethodPost, "/api/v1/projects/app/backups", nil, cookie)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "encrypted_to") {
		t.Fatalf("backup after turning off = %d %s", rec.Code, rec.Body.String())
	}

	// Two key changes audited with public keys only; no secret key anywhere.
	var n int
	if err := e.sqlDB.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'backup.encryption'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("encryption audits = %d, %v", n, err)
	}
	var leaks int
	if err := e.sqlDB.QueryRow(`SELECT (SELECT COUNT(*) FROM audit_log WHERE detail LIKE '%AGE-SECRET-KEY%')
		+ (SELECT COUNT(*) FROM settings WHERE value LIKE '%AGE-SECRET-KEY%')`).Scan(&leaks); err != nil || leaks != 0 {
		t.Fatalf("secret key stored: %d, %v", leaks, err)
	}
}
