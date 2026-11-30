//go:build integration

package local

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"
)

// helperFS is a projects dir on a real Docker host where the file helper
// runs. Under rootless Docker or Podman the helper refuses, so the test
// skips.
func helperFS(t *testing.T) (fsLocal, context.Context) {
	t.Helper()
	root := t.TempDir()
	l, err := New(Config{ProjectsDir: filepath.Join(root, "projects")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	if err := l.helperUsable(ctx); err != nil {
		if errors.Is(err, errNoHelper) && os.Getenv("CI") == "" {
			t.Skipf("file helper not usable here: %v", err)
		}
		t.Fatalf("file helper: %v", err)
	}
	// t.TempDir cannot delete what the helper leaves owned by uid 999.
	t.Cleanup(func() {
		_ = l.helperRemove(context.Background(), root, "projects")
	})
	return fsLocal{l}, ctx
}

// ownAs makes rel in project belong to uid 999 with mode 0700, the way a
// Postgres container leaves its data directory.
func ownAs(t *testing.T, f fsLocal, ctx context.Context, project, rel string) {
	t.Helper()
	// The parent is this user's, as when Windlass wrote it; one Docker made
	// as root would itself go through the helper.
	if err := os.MkdirAll(filepath.Dir(filepath.Join(f.l.cfg.ProjectsDir, project, rel)), 0o750); err != nil {
		t.Fatal(err)
	}
	p := helperMount + "/" + project + "/" + rel
	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c",
		"mkdir -p "+p+"/base && echo 17 > "+p+"/PG_VERSION && echo rows > "+p+"/base/1 && "+
			"ln "+p+"/base/1 "+p+"/base/1.link && ln -s base/1 "+p+"/latest && "+
			"chown -R 999:999 "+p+" && chmod -R go-rwx "+p); err != nil {
		t.Fatalf("make %s owned by 999: %v", rel, err)
	}
	if _, err := os.ReadDir(filepath.Join(f.l.cfg.ProjectsDir, project, rel)); !errors.Is(err, os.ErrPermission) && os.Geteuid() != 0 {
		t.Fatalf("%s is readable by this user (%v); the test proves nothing", rel, err)
	}
}

func ownerOf(t *testing.T, p string) uint32 {
	t.Helper()
	st, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Uid
}

// #174: a directory a container owns is backed up through Docker with its
// owner, restored with it, and the project can still be deleted.
func TestOwnedFilesRoundTripRealDocker(t *testing.T) {
	f, ctx := helperFS(t)
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	ownAs(t, f, ctx, "app", "data/pg")

	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatalf("ArchiveProject: %v", err)
	}
	if len(info.Owned) != 1 || info.Owned[0] != "data/pg" || len(info.Skipped) != 0 {
		t.Fatalf("Owned = %v, Skipped = %v", info.Owned, info.Skipped)
	}
	hdrs, data := readArchive(t, info.Path)
	if h := hdrs["data/pg/PG_VERSION"]; h == nil || h.Uid != 999 || h.Mode&0o777 != 0o600 || data["data/pg/PG_VERSION"] != "17\n" {
		t.Fatalf("data/pg/PG_VERSION in archive = %+v, %q", h, data["data/pg/PG_VERSION"])
	}

	// Change everything, then restore.
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c",
		"echo 18 > "+helperMount+"/app/data/pg/PG_VERSION && rm "+helperMount+"/app/data/pg/base/1"); err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	if got, _ := f.ReadFile(ctx, "app", "compose.yaml"); string(got) != "old" {
		t.Errorf("compose.yaml = %q", got)
	}
	pg := filepath.Join(dir, "data", "pg")
	if uid := ownerOf(t, pg); uid != 999 {
		t.Errorf("data/pg owner = %d, want 999", uid)
	}
	// Read the restored files back through Docker, as this user cannot.
	h, err := f.l.newFileHelper(ctx, dir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	rc, err := h.copyOut(ctx, "data/pg")
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	if err := tarEntries(rc, func(name string, uid int, body string) {
		got.WriteString(name + ":" + body + ";")
		if uid != 999 {
			t.Errorf("%s owner %d", name, uid)
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pg/PG_VERSION:17\n;", "pg/base/1:rows\n;", "pg/latest:;"} {
		if !strings.Contains(got.String(), want) {
			t.Errorf("restored data/pg lacks %q: %s", want, got.String())
		}
	}
	if entries, _ := os.ReadDir(f.l.cfg.ProjectsDir); len(entries) != 1 {
		t.Errorf("projects dir holds %d entries after restore, want only app", len(entries))
	}

	if err := f.RemoveProject(ctx, "app"); err != nil {
		t.Fatalf("RemoveProject: %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("project dir still there: %v", err)
	}
}

// A skipped directory the container owns is kept from the live project by a
// restore, moved through Docker since this user cannot move it.
func TestRestoreKeepsOwnedSkippedPathRealDocker(t *testing.T) {
	f, ctx := helperFS(t)
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	ownAs(t, f, ctx, "app", "data/pg")
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{Skip: map[string]string{"data/pg": "dump"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Owned) != 0 || len(info.Skipped) != 1 {
		t.Fatalf("Owned = %v, Skipped = %v", info.Owned, info.Skipped)
	}
	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c",
		"echo live > "+helperMount+"/app/data/pg/PG_VERSION"); err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	if uid := ownerOf(t, filepath.Join(dir, "data", "pg")); uid != 999 {
		t.Errorf("data/pg owner = %d", uid)
	}
	h, err := f.l.newFileHelper(ctx, dir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	rc, err := h.copyOut(ctx, "data/pg/PG_VERSION")
	if err != nil {
		t.Fatal(err)
	}
	var body string
	if err := tarEntries(rc, func(_ string, _ int, b string) { body = b }); err != nil {
		t.Fatal(err)
	}
	if body != "live\n" {
		t.Errorf("PG_VERSION = %q, want the live file kept", body)
	}
}

// A database directory skipped inside a directory its container owns is
// left out of the copy through Docker, not archived as a live copy, and a
// restore keeps it while giving the parent back its owner.
func TestSkipInsideOwnedDirRealDocker(t *testing.T) {
	f, ctx := helperFS(t)
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	ownAs(t, f, ctx, "app", "data/pg")
	data := helperMount + "/app/data"
	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c",
		"echo conf > "+data+"/extra.conf && chown 999:999 "+data+" "+data+"/extra.conf && chmod 700 "+data); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{Skip: map[string]string{"data/pg": "dump"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Owned) != 1 || info.Owned[0] != "data" || len(info.Skipped) != 1 || info.Skipped[0].Path != "data/pg" {
		t.Fatalf("Owned = %v, Skipped = %+v", info.Owned, info.Skipped)
	}
	hdrs, _ := readArchive(t, info.Path)
	for name := range hdrs {
		if atOrUnder(name, "data/pg") {
			t.Errorf("archive holds skipped %s", name)
		}
	}
	if hdrs["data/extra.conf"] == nil {
		t.Error("archive lacks data/extra.conf")
	}

	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c",
		"echo live > "+data+"/pg/PG_VERSION && rm "+data+"/extra.conf"); err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	if uid := ownerOf(t, filepath.Join(dir, "data")); uid != 999 {
		t.Errorf("data owner = %d, want 999", uid)
	}
	h, err := f.l.newFileHelper(ctx, dir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	for rel, want := range map[string]string{"data/pg/PG_VERSION": "live\n", "data/extra.conf": "conf\n"} {
		rc, err := h.copyOut(ctx, rel)
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		var body string
		if err := tarEntries(rc, func(_ string, _ int, b string) { body = b }); err != nil {
			t.Fatal(err)
		}
		if body != want {
			t.Errorf("%s = %q, want %q", rel, body, want)
		}
	}
	if entries, _ := os.ReadDir(f.l.cfg.ProjectsDir); len(entries) != 1 {
		t.Errorf("projects dir holds %d entries after restore, want only app", len(entries))
	}
}

// tarEntries calls fn for each entry of the tar rc, then closes it.
func tarEntries(rc io.ReadCloser, fn func(name string, uid int, body string)) error {
	defer rc.Close()
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		fn(hdr.Name, hdr.Uid, string(b))
	}
}

// A directory or file another user owns but this user can read, such as
// WordPress uploads at uid 33, goes through Docker too, so a restore gives
// it back to its owner rather than to Windlass.
func TestReadableForeignFilesKeepTheirOwnerRealDocker(t *testing.T) {
	f, ctx := helperFS(t)
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := helperMount + "/app"
	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c",
		"mkdir -p "+p+"/uploads/2026 && echo img > "+p+"/uploads/2026/a.jpg && chown -R 33:33 "+p+"/uploads && "+
			"chmod 755 "+p+"/uploads "+p+"/uploads/2026 && chmod 644 "+p+"/uploads/2026/a.jpg && "+
			"echo other > "+p+"/config/cache.txt && chown 1234:1234 "+p+"/config/cache.txt && chmod 644 "+p+"/config/cache.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(filepath.Join(dir, "uploads", "2026", "a.jpg")); err != nil {
		t.Fatalf("uploads should be readable here: %v", err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatalf("ArchiveProject: %v", err)
	}
	if !slicesEqualSorted(info.Owned, []string{"config/cache.txt", "uploads"}) {
		t.Fatalf("Owned = %v", info.Owned)
	}
	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c", "rm -rf "+p+"/uploads "+p+"/config/cache.txt"); err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	for rel, uid := range map[string]uint32{"uploads": 33, "uploads/2026": 33, "uploads/2026/a.jpg": 33, "config/cache.txt": 1234, "config": uint32(os.Geteuid())} { // #nosec G115 -- a uid fits
		if got := ownerOf(t, filepath.Join(dir, rel)); got != uid {
			t.Errorf("%s owner = %d, want %d", rel, got, uid)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "uploads", "2026", "a.jpg")); err != nil || string(b) != "img\n" {
		t.Errorf("a.jpg = %q, %v", b, err)
	}
}

// A directory a container owns that the backup does not hold, such as a
// database added after the backup, is kept by a restore rather than
// deleted from under the running database.
func TestRestoreKeepsOwnedPathsTheBackupLacksRealDocker(t *testing.T) {
	f, ctx := helperFS(t)
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	ownAs(t, f, ctx, "app", "data/pg")
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	if got, _ := f.ReadFile(ctx, "app", "compose.yaml"); string(got) != "old" {
		t.Errorf("compose.yaml = %q", got)
	}
	if uid := ownerOf(t, filepath.Join(dir, "data", "pg")); uid != 999 {
		t.Errorf("data/pg owner = %d, want 999 (kept)", uid)
	}
	h, err := f.l.newFileHelper(ctx, dir, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	rc, err := h.copyOut(ctx, "data/pg/PG_VERSION")
	if err != nil {
		t.Fatalf("data/pg/PG_VERSION after restore: %v", err)
	}
	_ = rc.Close()
}

// A database added inside a container's folder the backup holds is kept by
// a restore; a file a container wrote since the backup is not.
func TestRestoreLooksInsideHeldOwnedDirRealDocker(t *testing.T) {
	f, ctx := helperFS(t)
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	p := helperMount + "/app"
	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c",
		"mkdir -p "+p+"/data/redis && echo r > "+p+"/data/redis/dump.rdb && chown -R 999:999 "+p+"/data && chmod 755 "+p+"/data"); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	if !slicesEqualSorted(info.Owned, []string{"data"}) {
		t.Fatalf("Owned = %v", info.Owned)
	}
	if err := f.l.helperRun(ctx, f.l.cfg.ProjectsDir, "sh", "-c",
		"mkdir -p "+p+"/data/mysql && echo rows > "+p+"/data/mysql/ibdata1 && chown -R 999:999 "+p+"/data/mysql && chmod 700 "+p+"/data/mysql && "+
			"echo shell > "+p+"/planted.php && chown 33:33 "+p+"/planted.php"); err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	if uid := ownerOf(t, filepath.Join(dir, "data", "mysql")); uid != 999 {
		t.Errorf("data/mysql owner = %d, want 999 (kept)", uid)
	}
	if uid := ownerOf(t, filepath.Join(dir, "data", "redis")); uid != 999 {
		t.Errorf("data/redis owner = %d, want 999", uid)
	}
	if _, err := os.Lstat(filepath.Join(dir, "planted.php")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("planted.php after restore: %v, want it gone", err)
	}
}

func slicesEqualSorted(a, b []string) bool {
	a, b = append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return strings.Join(a, "\n") == strings.Join(b, "\n")
}
