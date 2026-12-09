package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/migrations"
)

func TestWriteLogsAuditEntryWithoutDetail(t *testing.T) {
	sqlDB, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	log := New(db.New(sqlDB), logger)

	ctx := context.Background()
	res, err := sqlDB.ExecContext(ctx, `INSERT INTO users (email, password_hash, role) VALUES (?, ?, ?)`, "alice@example.com", "hash", "admin")
	if err != nil {
		t.Fatal(err)
	}
	userID, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}

	log.Write(ctx, userID, "project.deploy", "project", "app", "192.0.2.10", map[string]any{"secret": "should-not-be-logged"})

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 || lines[0] == "" {
		t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
	}

	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("unmarshal log line: %v", err)
	}

	if got := entry["msg"]; got != "audit" {
		t.Errorf("msg = %v, want %q", got, "audit")
	}
	if got := entry["level"]; got != "INFO" {
		t.Errorf("level = %v, want %q", got, "INFO")
	}
	if got := entry["action"]; got != "project.deploy" {
		t.Errorf("action = %v, want %q", got, "project.deploy")
	}
	if got := entry["resource_type"]; got != "project" {
		t.Errorf("resource_type = %v, want %q", got, "project")
	}
	if got := entry["resource_id"]; got != "app" {
		t.Errorf("resource_id = %v, want %q", got, "app")
	}
	if got := entry["ip"]; got != "192.0.2.10" {
		t.Errorf("ip = %v, want %q", got, "192.0.2.10")
	}
	if got := entry["user_id"]; got != float64(userID) {
		t.Errorf("user_id = %v, want %d", got, userID)
	}
	if _, ok := entry["token_id"]; ok {
		t.Errorf("unexpected token_id in log entry: %v", entry["token_id"])
	}
	if _, ok := entry["detail"]; ok {
		t.Errorf("unexpected detail in log entry: %v", entry["detail"])
	}
}
