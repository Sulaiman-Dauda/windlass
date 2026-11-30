//go:build integration

package backups

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent/local"
	"github.com/windlass-dev/windlass/internal/events"
	"github.com/windlass-dev/windlass/internal/projects"
	"github.com/windlass-dev/windlass/internal/secrets"
)

// memS3 is a bucket in memory: PUT stores, GET returns, DELETE removes.
type memS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (m *memS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		m.objects[r.URL.Path] = b
	case http.MethodGet:
		b, ok := m.objects[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	case http.MethodDelete:
		delete(m.objects, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unsupported", http.StatusNotImplemented)
	}
}

// An encrypted backup goes to S3 as age ciphertext and comes back with the
// key on the real agent, leaving no download or decrypted copy behind.
func TestEncryptedS3BackupRestoresOnTheRealAgent(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	ag, err := local.New(local.Config{ProjectsDir: filepath.Join(root, "projects")})
	if err != nil {
		t.Fatal(err)
	}
	q := testQueries(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	box, _ := secrets.New(bytes.Repeat([]byte{1}, 32))
	bus := events.NewBus()
	proj := projects.New(q, ag, box, bus, logger)
	const name = "windlass-inttest-enc"
	if _, err := proj.Create(ctx, projects.CreateReq{Name: name}); err != nil {
		t.Fatal(err)
	}
	s := New(q, ag, proj, box, bus, logger)

	bucket := &memS3{objects: map[string][]byte{}}
	server := httptest.NewServer(bucket)
	defer server.Close()
	if err := s.SetS3Config(ctx, S3Config{Endpoint: server.URL, Region: "test", Bucket: "b",
		AccessKey: "a", SecretKey: "s"}); err != nil {
		t.Fatal(err)
	}
	key := newKey(t)
	turnOn(t, s, key)

	file := filepath.Join(root, "projects", name, "compose.yaml")
	if err := os.WriteFile(file, []byte("services: {web: {image: original:1}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Run(ctx, name, "manual", "s3", false)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if rec.EncryptedTo != key.Recipient().String() {
		t.Fatalf("encrypted_to = %q", rec.EncryptedTo)
	}
	bucket.mu.Lock()
	if len(bucket.objects) != 1 {
		t.Fatalf("bucket holds %d objects", len(bucket.objects))
	}
	for path, b := range bucket.objects {
		if !strings.HasSuffix(path, ".tar.gz.age") || !bytes.HasPrefix(b, []byte("age-encryption.org/v1\n")) ||
			bytes.Contains(b, []byte("original:1")) {
			t.Fatalf("object %s is not age ciphertext", path)
		}
	}
	bucket.mu.Unlock()

	if err := os.WriteFile(file, []byte("services: {web: {image: broken:9}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(ctx, name, rec.ID, nil, newKey(t).String()); err == nil {
		t.Fatal("restore with another key went ahead")
	}
	if err := s.Restore(ctx, name, rec.ID, nil, key.String()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	got, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(got), "original:1") {
		t.Fatalf("after restore: %q, %v", got, err)
	}
	// The archive the backup wrote stays, as it does for a plain S3
	// backup; the download and the decrypted copy must not.
	left, _ := os.ReadDir(filepath.Join(root, "backups"))
	for _, e := range left {
		if strings.HasPrefix(e.Name(), "restore-") || strings.HasPrefix(e.Name(), ".windlass-") {
			t.Errorf("left in the backups dir: %s", e.Name())
		}
	}
}
