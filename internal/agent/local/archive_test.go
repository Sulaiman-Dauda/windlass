package local

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/windlass-dev/windlass/internal/agent"
)

// Real tar.gz round trip on the actual filesystem, pure Go, runs anywhere.
func TestArchiveRestoreRoundTrip(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()

	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"compose.yaml":    "services:\n  web:\n    image: nginx\n",
		".env":            "KEY=value\n",
		"config/app.conf": "setting = 1\n",
	}
	for name, content := range files {
		if err := f.WriteFile(ctx, "app", name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	spool, n, err := f.SpoolFile(ctx, strings.NewReader("database dump"))
	if err != nil || n != int64(len("database dump")) {
		t.Fatalf("SpoolFile = %d, %v", n, err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{ExtraFiles: map[string]string{
		".windlass/backup/db_dump.sql": spool,
	}})
	if err != nil {
		t.Fatalf("ArchiveProject: %v", err)
	}
	if info.Size == 0 || !strings.HasSuffix(info.Path, ".tar.gz") {
		t.Errorf("info = %+v", info)
	}

	// Wreck the project, then restore.
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "junk.txt", []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}

	for name, want := range files {
		got, err := f.ReadFile(ctx, "app", name)
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v (want %q)", name, got, err, want)
		}
	}
	if got, err := f.ReadFile(ctx, "app", ".windlass/backup/db_dump.sql"); err != nil || string(got) != "database dump" {
		t.Errorf("injected dump = %q, %v", got, err)
	}
	// Files created after the backup are gone (full restore semantics).
	if _, err := f.ReadFile(ctx, "app", "junk.txt"); err == nil {
		t.Error("junk.txt survived restore")
	}
}

// A restore leaves the archived dump in .windlass/backup for a manual
// import. The next backup must not carry it again as though it were new.
func TestArchiveSkipsTheDumpARestoreLeft(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", ".windlass/backup/db_dump.sql", []byte("old dump"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadFile(ctx, "app", "compose.yaml"); err != nil {
		t.Fatalf("restore lost compose.yaml: %v", err)
	}
	if got, err := f.ReadFile(ctx, "app", ".windlass/backup/db_dump.sql"); err == nil {
		t.Fatalf("archive without a dump restored the old one: %q", got)
	}
}

// A crash can leave a spool or half-written archive in the backups dir.
// Before a spool only old ones are removed, since recent ones may belong to a
// backup still running. At startup they all go. A finished backup stays.
func TestRemoveLeftovers(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	dir, err := f.BackupsDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-leftoverAge - time.Hour)
	for name, mtime := range map[string]time.Time{
		".windlass-spool-old":   old,
		".windlass-archive-old": old,
		".windlass-spool-new":   time.Now(),
		"app-20260101.tar.gz":   old,
		// A project may be called restore-something.
		"restore-app-20260101.tar.gz": old,
		decryptPrefix + "new":         time.Now(),
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	// Only files: a folder may hold the one copy of something.
	if err := os.Mkdir(filepath.Join(dir, ".windlass-replaced-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	left := func() string {
		var names []string
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return strings.Join(names, ",")
	}
	f.l.removeLeftovers(false)
	if got := left(); got != ".windlass-decrypt-new,.windlass-replaced-1,.windlass-spool-new,app-20260101.tar.gz,restore-app-20260101.tar.gz" {
		t.Fatalf("left = %v", got)
	}
	// New is what runs at the panel's start.
	if _, err := New(f.l.cfg); err != nil {
		t.Fatal(err)
	}
	if got := left(); got != ".windlass-replaced-1,app-20260101.tar.gz,restore-app-20260101.tar.gz" {
		t.Fatalf("left at startup = %v", got)
	}
}

// An extra file must be a regular file inside the backups dir, so a caller
// cannot copy another file on the node into a backup.
func TestArchiveExtraMustBeASpooledFile(t *testing.T) {
	f, root := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(outside, []byte("not for backups"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := f.BackupsDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, ".windlass-spool-link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"outside": outside,
		"escape":  filepath.Join(dir, "..", "secret.txt"),
		"symlink": link,
		"dir":     dir + "/.",
	} {
		if _, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{ExtraFiles: map[string]string{"dump.sql": src}}); err == nil {
			t.Errorf("%s: extra %s was archived", name, src)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tar.gz") || strings.HasPrefix(e.Name(), ".windlass-") && e.Name() != ".windlass-spool-link" {
			t.Errorf("refused archive left %s behind", e.Name())
		}
	}
}

func TestSpoolFileRemovesPartialFileOnError(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, _, err := f.SpoolFile(ctx, io.MultiReader(strings.NewReader("part"), errReader{})); err == nil {
		t.Fatal("spool of a failing reader succeeded")
	}
	dir, _ := f.BackupsDir(ctx)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("failed spool left %d files", len(entries))
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("dump stream broke") }

func TestRestoreRejectsOutsideArchive(t *testing.T) {
	f, root := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", root+"/evil.tar.gz", nil); err == nil {
		t.Error("archive outside backups dir accepted")
	}
}

func TestRemoveArchiveScoped(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveArchive(ctx, info.Path); err != nil {
		t.Errorf("RemoveArchive: %v", err)
	}
	if err := f.RemoveArchive(ctx, "/etc/passwd"); err == nil {
		t.Error("RemoveArchive accepted a path outside the backups dir")
	}
}

func TestArchiveNamesDoNotCollide(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("services: {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	first, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Path == second.Path {
		t.Fatalf("consecutive backups collided at %s", first.Path)
	}
}

// Links come back with their targets. Before v0.64 a backup wrote every
// link with an empty target and the restore dropped it.
func TestRestoreKeepsSymlinks(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "releases/v2/index.html", []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"current":           "releases/v2",
		"releases/latest":   "v2",
		"certs":             "/etc/ssl/certs",
		"releases/v2/index": "index.html",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "current")); err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	for name, want := range links {
		if got, err := os.Readlink(filepath.Join(dir, name)); err != nil || got != want {
			t.Errorf("%s -> %q, %v; want %q", name, got, err, want)
		}
	}
	if got, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "current", "index.html"))); err != nil || string(got) != "v2" {
		t.Errorf("current/index.html = %q, %v", got, err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(dir)); len(entries) != 1 {
		t.Errorf("projects dir holds %d entries after restore, want only app", len(entries))
	}
}

// writeArchive builds a tar.gz in the backups dir from raw entries, as a
// damaged or tampered archive would arrive. A body shorter than its header's
// size stops the archive there.
func writeArchive(t *testing.T, f fsLocal, entries []tarEntry) string {
	t.Helper()
	dir, err := f.BackupsDir(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "crafted.tar.gz")
	out, err := os.Create(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	truncated := false
	for _, e := range entries {
		if err := tw.WriteHeader(&e.hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
		if int64(len(e.body)) < e.hdr.Size {
			truncated = true
			break
		}
	}
	if !truncated {
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
	} else if err := tw.Flush(); err == nil {
		t.Fatal("short entry flushed cleanly")
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

type tarEntry struct {
	hdr  tar.Header
	body string
}

// A file cut short fails the restore and leaves the project as it was.
// Before v0.64 every file was also capped at 2 GiB without an error.
func TestRestoreOfAShortFileFailsAndKeepsTheProject(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := writeArchive(t, f, []tarEntry{
		{tar.Header{Name: "compose.yaml", Typeflag: tar.TypeReg, Mode: 0o644, Size: 8}, "restored"},
		{tar.Header{Name: "data.bin", Typeflag: tar.TypeReg, Mode: 0o644, Size: 100}, "only ten b"},
	})
	if err := f.RestoreProject(ctx, "app", path, nil); err == nil {
		t.Fatal("restore of a short file succeeded")
	}
	if got, err := f.ReadFile(ctx, "app", "compose.yaml"); err != nil || string(got) != "live" {
		t.Fatalf("project after a failed restore: compose.yaml = %q, %v", got, err)
	}
}

// No entry is written through a link, wherever the link points: links are
// made after every file, inside a root on the staging dir.
func TestRestoreNeverWritesThroughALink(t *testing.T) {
	f, root := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	path := writeArchive(t, f, []tarEntry{
		{tar.Header{Name: "out", Typeflag: tar.TypeSymlink, Linkname: outside}, ""},
		{tar.Header{Name: "out/pwned", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2}, "hi"},
	})
	if err := f.RestoreProject(ctx, "app", path, nil); err == nil {
		t.Fatal("restore of a file under a link entry succeeded")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("restore wrote %d entries outside the project", len(entries))
	}
}

// A socket in the project holds no data; before v0.64 it failed the
// whole backup.
func TestArchiveSkipsSockets(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "app.sock"))
	if err != nil {
		t.Skipf("unix socket: %v", err)
	}
	defer ln.Close()
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatalf("backup of a project holding a socket: %v", err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadFile(ctx, "app", "compose.yaml"); err != nil {
		t.Fatal(err)
	}
}

// Files a restore cannot delete, such as a container's database directory,
// stop it before anything moves. Before v0.64 the restore deleted what it
// could first and left the project half gone.
func TestRestoreRefusesUndeletableFilesBeforeChangingAnything(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	f, _ := newFS(t)
	ctx := context.Background()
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
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "pgdata")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "PG_VERSION"), []byte("17"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- a directory, made unwritable but still walkable
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) // #nosec G302 -- a directory

	err = f.RestoreProject(ctx, "app", info.Path, nil)
	if err == nil || !strings.Contains(err.Error(), "pgdata") {
		t.Fatalf("restore = %v, want a refusal naming pgdata", err)
	}
	if got, err := f.ReadFile(ctx, "app", "compose.yaml"); err != nil || string(got) != "live" {
		t.Fatalf("compose.yaml = %q, %v; the project changed", got, err)
	}
	if got, err := os.ReadFile(filepath.Clean(filepath.Join(locked, "PG_VERSION"))); err != nil || string(got) != "17" {
		t.Fatalf("pgdata/PG_VERSION = %q, %v", got, err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(dir)); len(entries) != 1 {
		t.Fatalf("projects dir holds %d entries, want only app", len(entries))
	}
}

// Links come back exactly as archived or not at all: a link under another
// link of the same archive, or two of one name, is refused. Neither comes
// from ArchiveProject.
func TestRestoreRefusesLinksInsideLinks(t *testing.T) {
	for name, entries := range map[string][]tarEntry{
		"inside": {
			{tar.Header{Name: "b", Typeflag: tar.TypeDir, Mode: 0o755}, ""},
			{tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "b"}, ""},
			{tar.Header{Name: "a/c", Typeflag: tar.TypeSymlink, Linkname: "x"}, ""},
		},
		"inside, listed first": {
			{tar.Header{Name: "a/c", Typeflag: tar.TypeSymlink, Linkname: "x"}, ""},
			{tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "b"}, ""},
		},
		"twice": {
			{tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "x"}, ""},
			{tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "y"}, ""},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newFS(t)
			ctx := context.Background()
			if _, err := f.EnsureProject(ctx, "app"); err != nil {
				t.Fatal(err)
			}
			if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("live"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := f.RestoreProject(ctx, "app", writeArchive(t, f, entries), nil); err == nil {
				t.Fatal("restore succeeded")
			}
			if got, err := f.ReadFile(ctx, "app", "compose.yaml"); err != nil || string(got) != "live" {
				t.Fatalf("compose.yaml = %q, %v", got, err)
			}
		})
	}
}

// An archive from before v0.64 holds links with empty targets, and pipes
// or devices from any archive are not made; the rest restores.
func TestRestoreSkipsEmptyLinksPipesAndDevices(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	path := writeArchive(t, f, []tarEntry{
		{tar.Header{Name: "compose.yaml", Typeflag: tar.TypeReg, Mode: 0o644, Size: 8}, "restored"},
		{tar.Header{Name: "old-link", Typeflag: tar.TypeSymlink}, ""},
		{tar.Header{Name: "fifo", Typeflag: tar.TypeFifo, Mode: 0o644}, ""},
		{tar.Header{Name: "null", Typeflag: tar.TypeChar, Mode: 0o666, Devmajor: 1, Devminor: 3}, ""},
		{tar.Header{Name: "disk", Typeflag: tar.TypeBlock, Mode: 0o660, Devmajor: 8}, ""},
	})
	if err := f.RestoreProject(ctx, "app", path, nil); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	if got, err := f.ReadFile(ctx, "app", "compose.yaml"); err != nil || string(got) != "restored" {
		t.Fatalf("compose.yaml = %q, %v", got, err)
	}
	for _, name := range []string{"old-link", "fifo", "null", "disk"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s was created: %v", name, err)
		}
	}
}

// A named pipe in the project holds no data and does not stop a backup.
func TestArchiveSkipsPipes(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatalf("backup of a project holding a pipe: %v", err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "pipe")); !os.IsNotExist(err) {
		t.Fatalf("pipe restored: %v", err)
	}
}

// A restore stops when its context ends, leaving the project as it was.
func TestRestoreStopsOnCancel(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.RestoreProject(cancelled, "app", info.Path, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("restore = %v, want context.Canceled", err)
	}
	if got, _ := f.ReadFile(ctx, "app", "compose.yaml"); string(got) != "live" {
		t.Fatalf("compose.yaml = %q", got)
	}
}

func TestUnescapeMountPath(t *testing.T) {
	for in, want := range map[string]string{
		`/srv/app`:            "/srv/app",
		`/srv/my\040app/data`: "/srv/my app/data",
		`/srv/tab\011x`:       "/srv/tab\tx",
		`/srv/a\0`:            `/srv/a\0`,
		`/srv/a\999`:          `/srv/a\999`,
	} {
		if got := unescapeMountPath(in); got != want {
			t.Errorf("unescapeMountPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// Bytes damaged in a way that still inflates pass tar; only the gzip
// checksum at the end of the stream catches them, so a restore reads to it.
func TestRestoreRefusesADamagedArchive(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("backed up"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(info.Path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-8] ^= 0xff                                    // the CRC-32 of the whole stream
	if err := os.WriteFile(info.Path, data, 0o600); err != nil { // #nosec G703 -- the test's own archive in its temp dir
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = f.RestoreProject(ctx, "app", info.Path, nil)
	if err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("restore of a damaged archive = %v", err)
	}
	if got, err := f.ReadFile(ctx, "app", "compose.yaml"); err != nil || string(got) != "live" {
		t.Fatalf("project after a refused restore: %q, %v", got, err)
	}
}

// Files and directories come back with their archived modes whatever the
// umask, and the project directory keeps its own.
func TestRestoreKeepsModes(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	old := unix.Umask(0o077)
	defer unix.Umask(old)
	want := map[string]os.FileMode{
		"config":          0o755,
		"config/app.conf": 0o644,
		"run.sh":          0o755,
		"private":         0o700,
		"private/key":     0o600,
		"shared":          0o775,
		"shared/r.txt":    0o444,
	}
	for _, name := range []string{"config", "private", "shared"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := []string{"config/app.conf", "run.sh", "private/key", "shared/r.txt"}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range append(files, "config", "private", "shared") {
		if err := os.Chmod(filepath.Join(dir, name), want[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o751); err != nil { // #nosec G302 -- a directory; the restore must keep this mode
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", info.Path, nil); err != nil {
		t.Fatalf("restore: %v", err)
	}
	for name, mode := range want {
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != mode {
			t.Errorf("%s = %v, want %v", name, fi.Mode().Perm(), mode)
		}
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o751 {
		t.Errorf("project dir = %v, %v; want 0751", fi.Mode().Perm(), err)
	}
}

// A path the live project holds that this user cannot read, as a database
// directory a container owns, is kept by a restore when the archive does
// not hold it, and not when the archive has it or leaves out a path above.
func TestOwnedNotInArchive(t *testing.T) {
	live, staging := t.TempDir(), t.TempDir()
	for _, d := range []string{"data/pg", "data/redis", "cache/x", "keep/db/inner"} {
		if err := os.MkdirAll(filepath.Join(live, d), 0o755); err != nil { // #nosec G301 -- test directories, made unreadable below
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(staging, "data", "redis"), 0o755); err != nil { // #nosec G301 -- a test directory
		t.Fatal(err)
	}
	locked := []string{"data/pg", "data/redis", "cache/x", "keep/db"}
	for _, d := range locked {
		if err := os.Chmod(filepath.Join(live, d), 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, d := range locked {
			_ = os.Chmod(filepath.Join(live, d), 0o755) // #nosec G302 -- a directory, made readable for cleanup
		}
	})
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	got, err := ownedNotInArchive(live, staging,
		[]agent.SkippedPath{{Path: "keep", Kind: agent.SkipRequested}},
		map[string]byte{"cache/x/file": tar.TypeReg})
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, p := range got {
		paths = append(paths, p.Path)
	}
	if !slices.Equal(paths, []string{"data/pg"}) {
		t.Fatalf("kept %v, want [data/pg]", paths)
	}
}

// A link in staging on the way to a live path is not followed: the path is
// not held, so it is found, and planCarry refuses rather than deleting it.
func TestOwnedNotInArchiveFollowsNoLink(t *testing.T) {
	live, staging, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(live, "a", "db"), 0o755); err != nil { // #nosec G301 -- a test directory, made unreadable below
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(elsewhere, "db"), 0o755); err != nil { // #nosec G301 -- a test directory
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(staging, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(live, "a", "db"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(live, "a", "db"), 0o755) }) // #nosec G302 -- a directory, made readable for cleanup
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	got, err := ownedNotInArchive(live, staging, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "a/db" {
		t.Fatalf("found %+v, want a/db", got)
	}
}
