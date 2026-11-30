package local

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
)

// readArchive returns each entry's header and content.
func readArchive(t *testing.T, p string) (map[string]*tar.Header, map[string]string) {
	t.Helper()
	in, err := os.Open(filepath.Clean(p))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	hdrs, data := map[string]*tar.Header{}, map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return hdrs, data
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		hdrs[hdr.Name], data[hdr.Name] = hdr, string(b)
	}
}

// A path the backup is told to skip, such as a database's files when its
// dump is included, is left out, named in the result and in the manifest.
func TestArchiveSkipsAndRecordsPaths(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"compose.yaml": "services: {}\n", "data/pg/PG_VERSION": "17", "data/keep.txt": "keep",
	} {
		if err := f.WriteFile(ctx, "app", name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{
		Skip: map[string]string{"data/pg/": "the database dump covers it"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []agent.SkippedPath{{Path: "data/pg", Kind: agent.SkipRequested, Reason: "the database dump covers it"}}
	if !slices.Equal(info.Skipped, want) {
		t.Errorf("Skipped = %+v, want %+v", info.Skipped, want)
	}
	hdrs, data := readArchive(t, info.Path)
	for name := range hdrs {
		if strings.HasPrefix(name, "data/pg") {
			t.Errorf("archive holds skipped %s", name)
		}
	}
	if data["data/keep.txt"] != "keep" {
		t.Errorf("data/keep.txt = %q", data["data/keep.txt"])
	}
	var m archiveManifest
	if err := json.Unmarshal([]byte(data[manifestPath]), &m); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if m.Version != manifestVersion || !slices.Equal(m.Skipped, want) {
		t.Errorf("manifest = %+v", m)
	}

	if _, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{Skip: map[string]string{"../x": "no"}}); err == nil {
		t.Error("a skip path outside the project was accepted")
	}
}

// A restore keeps the skipped paths from the project as it is now: the
// archive does not hold them, and deleting them would start the database on
// an empty directory.
func TestRestoreKeepsSkippedPaths(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := f.WriteFile(ctx, "app", name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("compose.yaml", "old")
	write("data/pg/PG_VERSION", "16")
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{Skip: map[string]string{"data/pg": "dump"}})
	if err != nil {
		t.Fatal(err)
	}
	write("compose.yaml", "new")
	write("data/pg/PG_VERSION", "17")
	write("data/pg/base/1", "rows")

	if err := f.RestoreProject(ctx, "app", info.Path); err != nil {
		t.Fatalf("RestoreProject: %v", err)
	}
	for name, want := range map[string]string{
		"compose.yaml": "old", "data/pg/PG_VERSION": "17", "data/pg/base/1": "rows",
	} {
		if got, err := f.ReadFile(ctx, "app", name); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
}

// With no Docker to copy them, unreadable paths are left out and named with
// why, rather than failing the whole backup as before v0.64.
func TestArchiveSkipsUnreadableWithoutHelper(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads anything")
	}
	f, _ := newFS(t)
	ctx := context.Background()
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "pgdata")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "secret.key")
	if err := os.WriteFile(secret, []byte("k"), 0o000); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- a directory, made unreadable
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) // #nosec G302 -- a directory

	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{})
	if err != nil {
		t.Fatalf("ArchiveProject: %v", err)
	}
	var paths []string
	for _, s := range info.Skipped {
		paths = append(paths, s.Path)
		if s.Kind != agent.SkipUnreadable || !strings.Contains(s.Reason, "Docker") {
			t.Errorf("%s reason = %q", s.Path, s.Reason)
		}
	}
	slices.Sort(paths)
	if !slices.Equal(paths, []string{"pgdata", "secret.key"}) || len(info.Owned) != 0 {
		t.Errorf("Skipped = %v, Owned = %v", paths, info.Owned)
	}
	hdrs, _ := readArchive(t, info.Path)
	if hdrs["pgdata"] != nil || hdrs["secret.key"] != nil || hdrs["compose.yaml"] == nil {
		t.Errorf("archive entries wrong: %v", slices.Collect(func(yield func(string) bool) {
			for k := range hdrs {
				if !yield(k) {
					return
				}
			}
		}))
	}
}

// ownedArchive writes a tar.gz whose entries are marked as copied through
// Docker.
func ownedArchive(t *testing.T, f fsLocal, entries []*tar.Header) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		if h.PAXRecords == nil && h.Name != "plain" {
			h.PAXRecords = map[string]string{ownedRecord: "1"}
		}
		h.Format = tar.FormatPAX
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size > 0 {
			if _, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	dir, err := f.BackupsDir(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "owned.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Owned entries are written as root through Docker, so none may sit under a
// link the archive makes, and none comes back setuid.
func TestExtractOwnedEntries(t *testing.T) {
	f, _ := newFS(t)
	reg := func(name string, mode int64) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: 1, Uid: 999, Gid: 999}
	}
	link := func(name, target string, owned bool) *tar.Header {
		h := &tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target}
		if !owned {
			h.PAXRecords = map[string]string{"WINDLASS.other": "1"}
		}
		return h
	}
	refused := map[string][]*tar.Header{
		"under an owned link": {link("pg/l", "/windlass-host/other", true), reg("pg/l/x", 0o600)},
		"under a plain link":  {link("pg", "/windlass-host/other", false), reg("pg/x", 0o600)},
		"hard link via link":  {link("pg", "/windlass-host", false), {Typeflag: tar.TypeLink, Name: "h", Linkname: "pg/other/x"}},
		"hard link outside":   {{Typeflag: tar.TypeLink, Name: "h", Linkname: "../x"}},
		"device":              {{Typeflag: tar.TypeChar, Name: "pg/dev"}},
	}
	for name, entries := range refused {
		dst := t.TempDir()
		if _, err := extractArchive(context.Background(), ownedArchive(t, f, entries), dst, io.Discard); err == nil {
			t.Errorf("%s: extracted", name)
		}
	}

	var spool bytes.Buffer
	dst := t.TempDir()
	has, err := extractArchive(context.Background(), ownedArchive(t, f, []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "pg", Mode: 0o700, Uid: 999, Gid: 999},
		reg("pg/bin", 0o4755),
	}), dst, &spool)
	if err != nil || !has {
		t.Fatalf("extract = %v, %v", has, err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "pg")); !os.IsNotExist(err) {
		t.Errorf("owned pg was extracted as this user: %v", err)
	}
	tr := tar.NewReader(&spool)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Uid != 999 || hdr.Mode&0o6000 != 0 {
			t.Errorf("%s uid %d mode %o", hdr.Name, hdr.Uid, hdr.Mode)
		}
	}
}

// An archive with files a container owned cannot be restored without
// Docker, and stops before anything changes.
func TestRestoreOwnedWithoutHelperChangesNothing(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	dir, err := f.EnsureProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := ownedArchive(t, f, []*tar.Header{
		{Typeflag: tar.TypeReg, Name: "compose.yaml", Mode: 0o644, Size: 1, PAXRecords: map[string]string{"x.y": "1"}},
		{Typeflag: tar.TypeDir, Name: "pg", Mode: 0o700, Uid: 999, Gid: 999},
	})
	if err := f.RestoreProject(ctx, "app", p); err == nil || !strings.Contains(err.Error(), "Docker") {
		t.Fatalf("restore = %v, want a refusal naming Docker", err)
	}
	if got, err := f.ReadFile(ctx, "app", "compose.yaml"); err != nil || string(got) != "live" {
		t.Fatalf("compose.yaml = %q, %v", got, err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(dir)); len(entries) != 1 {
		t.Fatalf("projects dir holds %d entries, want only app", len(entries))
	}
}
