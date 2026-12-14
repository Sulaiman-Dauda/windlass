package local

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
)

// dockerVolumeTar is a tar as Docker's archive API writes a volume helper's
// mount: every name under windlass-host, then trailer, then tail.
func dockerVolumeTar(t *testing.T, tail []byte, entries ...rawEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return append(buf.Bytes(), tail...)
}

// readTar returns each entry's header and content of an uncompressed tar.
func readTar(t *testing.T, data []byte) (map[string]*tar.Header, map[string]string) {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	hdrs, bodies := map[string]*tar.Header{}, map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return hdrs, bodies
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		hdrs[hdr.Name], bodies[hdr.Name] = hdr, string(b)
	}
}

func volumeSample(t *testing.T, tail []byte) []byte {
	return dockerVolumeTar(t, tail,
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeDir, Name: "windlass-host/", Mode: 0o755, Uid: 33, Gid: 33}},
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "windlass-host/a.jpg", Mode: 0o640, Uid: 33, Gid: 33}, body: "image"},
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeLink, Name: "windlass-host/b.jpg", Linkname: "windlass-host/a.jpg"}},
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeSymlink, Name: "windlass-host/latest", Linkname: "a.jpg"}},
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeFifo, Name: "windlass-host/pipe"}},
	)
}

// A volume's entries go under its archive directory with the volume record,
// hard links renamed with them, and pipes left out.
func TestCopyVolumeEntries(t *testing.T) {
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	size, reason, err := copyVolumeEntries(context.Background(), tw, bytes.NewReader(volumeSample(t, make([]byte, 4096))), "uploads")
	if err != nil || reason != "" {
		t.Fatalf("copy = %q, %v", reason, err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if size != 5 {
		t.Fatalf("size = %d, want 5", size)
	}
	hdrs, bodies := readTar(t, out.Bytes())
	prefix := ".windlass/volumes/uploads"
	want := []string{prefix, prefix + "/a.jpg", prefix + "/b.jpg", prefix + "/latest"}
	got := slices.Sorted(func(yield func(string) bool) {
		for k := range hdrs {
			if !yield(k) {
				return
			}
		}
	})
	if !slices.Equal(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	if h := hdrs[prefix+"/a.jpg"]; h.Uid != 33 || h.Mode != 0o640 || bodies[prefix+"/a.jpg"] != "image" {
		t.Fatalf("a.jpg = uid %d mode %o %q", h.Uid, h.Mode, bodies[prefix+"/a.jpg"])
	}
	if h := hdrs[prefix+"/b.jpg"]; h.Linkname != prefix+"/a.jpg" {
		t.Fatalf("hard link to %q", h.Linkname)
	}
	if h := hdrs[prefix+"/latest"]; h.Linkname != "a.jpg" {
		t.Fatalf("symlink to %q", h.Linkname)
	}
	for name, h := range hdrs {
		if h.PAXRecords[volumeRecord] != "uploads" {
			t.Fatalf("%s has no volume record", name)
		}
	}
}

// A stream that breaks inside a file, as when the file shrinks while it is
// read, marks the volume failed but leaves the archive readable: the file is
// padded to the size its header gave.
func TestCopyVolumeEntriesPadsABrokenFile(t *testing.T) {
	full := dockerVolumeTar(t, nil,
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeDir, Name: "windlass-host/", Mode: 0o755}},
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "windlass-host/db.sqlite", Mode: 0o644}, body: strings.Repeat("d", 2000)},
	)
	cut := full[:512*3+100] // the dir header, the file header and 100 bytes of it
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	_, reason, err := copyVolumeEntries(context.Background(), tw, bytes.NewReader(cut), "data")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reason, "db.sqlite") {
		t.Fatalf("reason = %q, want the file named", reason)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	hdrs, bodies := readTar(t, out.Bytes())
	if got := bodies[".windlass/volumes/data/db.sqlite"]; len(got) != 2000 || hdrs[".windlass/volumes/data/db.sqlite"] == nil {
		t.Fatalf("padded file is %d bytes, want 2000", len(got))
	}
}

// Docker appends an error's text to a body it has begun, after a tar that
// reads as whole. That must not pass as a clean copy.
func TestCopyVolumeEntriesRefusesTextAfterTheTar(t *testing.T) {
	tw := tar.NewWriter(io.Discard)
	_, reason, err := copyVolumeEntries(context.Background(), tw,
		bytes.NewReader(volumeSample(t, []byte("lstat /windlass-host/x: no such file"))), "uploads")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reason, "did not end cleanly") {
		t.Fatalf("reason = %q", reason)
	}
}

// Podman's Docker API names a volume mount's entries from its root.
func TestCopyVolumeEntriesTakesPodmanNames(t *testing.T) {
	data := dockerVolumeTar(t, nil,
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeDir, Name: "/", Mode: 0o755}},
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "/d/f", Mode: 0o644}, body: "x"},
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeLink, Name: "/g", Linkname: "/d/f"}},
	)
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if _, reason, err := copyVolumeEntries(context.Background(), tw, bytes.NewReader(data), "uploads"); err != nil || reason != "" {
		t.Fatalf("copy = %q, %v", reason, err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	hdrs, bodies := readTar(t, out.Bytes())
	if bodies[".windlass/volumes/uploads/d/f"] != "x" || hdrs[".windlass/volumes/uploads/g"].Linkname != ".windlass/volumes/uploads/d/f" {
		t.Fatalf("entries = %v", bodies)
	}
}

func TestCopyVolumeEntriesRefusesAnEntryOutsideTheMount(t *testing.T) {
	data := dockerVolumeTar(t, nil, rawEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "etc/passwd", Mode: 0o644}, body: "x"})
	_, reason, err := copyVolumeEntries(context.Background(), tar.NewWriter(io.Discard), bytes.NewReader(data), "uploads")
	if err != nil || !strings.Contains(reason, "unexpected entry") {
		t.Fatalf("copy = %q, %v", reason, err)
	}
}

// A volume entry comes back under the helper's mount with its owner, but
// never setuid, and an earlier restore's hold is never put back.
func TestVolumeEntries(t *testing.T) {
	var archived bytes.Buffer
	tw := tar.NewWriter(&archived)
	if _, _, err := copyVolumeEntries(context.Background(), tw, bytes.NewReader(volumeSample(t, nil)), "uploads"); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: ".windlass/volumes/uploads/run", Mode: 0o4755, Size: 1,
		PAXRecords: map[string]string{volumeRecord: "uploads"}, Format: tar.FormatPAX}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	// Old contents an earlier restore left in the volume are not put back.
	for _, h := range []tar.Header{
		{Typeflag: tar.TypeDir, Name: ".windlass/volumes/uploads/.windlass-replaced-old", Mode: 0o755},
		{Typeflag: tar.TypeDir, Name: ".windlass/volumes/uploads/.windlass-replaced-old/sub", Mode: 0o755},
		{Typeflag: tar.TypeReg, Name: ".windlass/volumes/uploads/.windlass-replaced-old.root", Mode: 0o644},
	} {
		h.PAXRecords, h.Format = map[string]string{volumeRecord: "uploads"}, tar.FormatPAX
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
	}
	// Another volume's entry is not this one's.
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: ".windlass/volumes/cache", Mode: 0o755,
		PAXRecords: map[string]string{volumeRecord: "cache"}, Format: tar.FormatPAX}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	var sent volumeCount
	if err := volumeEntries(bytes.NewReader(archived.Bytes()), &out, "uploads", &sent); err != nil {
		t.Fatal(err)
	}
	hdrs, bodies := readTar(t, out.Bytes())
	// a.jpg, b.jpg, latest and run below the top directory; 5 + 1 bytes.
	if sent != (volumeCount{entries: 4, bytes: 6}) {
		t.Fatalf("sent = %+v", sent)
	}
	if bodies["windlass-host/a.jpg"] != "image" || hdrs["windlass-host/a.jpg"].Uid != 33 {
		t.Fatalf("a.jpg = %+v", hdrs["windlass-host/a.jpg"])
	}
	if h := hdrs["windlass-host/b.jpg"]; h == nil || h.Linkname != "windlass-host/a.jpg" {
		t.Fatalf("hard link = %+v", h)
	}
	if h := hdrs["windlass-host/run"]; h == nil || h.Mode != 0o755 {
		t.Fatalf("run = %+v, want mode 755", h)
	}
	if _, ok := hdrs["windlass-host"]; !ok {
		t.Fatal("the volume's own directory is missing")
	}
	for name := range hdrs {
		if strings.Contains(name, "cache") {
			t.Fatalf("another volume's entry %s came through", name)
		}
		if strings.Contains(name, volumeHoldPrefix) {
			t.Fatalf("an old hold's entry %s came through", name)
		}
	}

	for _, bad := range []tar.Header{
		{Typeflag: tar.TypeLink, Name: ".windlass/volumes/uploads/x", Linkname: "compose.yaml"},
	} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		bad.PAXRecords, bad.Format = map[string]string{volumeRecord: "uploads"}, tar.FormatPAX
		if err := tw.WriteHeader(&bad); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := volumeEntries(bytes.NewReader(b.Bytes()), io.Discard, "uploads", &volumeCount{}); err == nil {
			t.Errorf("%s: no error", bad.Name)
		}
	}
}

func TestDrainClean(t *testing.T) {
	if err := drainClean(bytes.NewReader(make([]byte, 100000))); err != nil {
		t.Fatalf("zeros: %v", err)
	}
	if err := drainClean(bytes.NewReader(append(make([]byte, 40000), "boom"...))); err == nil {
		t.Fatal("text after zeros passed")
	}
}

// volumeArchive writes a gzipped archive with a project file, two volumes
// and a manifest recording them.
func volumeArchive(t *testing.T, f fsLocal, vols []archivedVolume, extra ...rawEntry) string {
	t.Helper()
	rec := func(key string) map[string]string { return map[string]string{volumeRecord: key} }
	entries := []rawEntry{
		{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "compose.yaml", Mode: 0o644}, body: "restored"},
		{hdr: tar.Header{Typeflag: tar.TypeDir, Name: ".windlass/volumes/uploads", Mode: 0o755, PAXRecords: rec("uploads")}},
		{hdr: tar.Header{Typeflag: tar.TypeReg, Name: ".windlass/volumes/uploads/a.jpg", Mode: 0o644, PAXRecords: rec("uploads")}, body: "image"},
		{hdr: tar.Header{Typeflag: tar.TypeDir, Name: ".windlass/volumes/cache", Mode: 0o755, PAXRecords: rec("cache")}},
		{hdr: tar.Header{Typeflag: tar.TypeReg, Name: ".windlass/volumes/cache/c", Mode: 0o644, PAXRecords: rec("cache")}, body: "cached"},
	}
	entries = append(entries, extra...)
	p := rawArchive(t, f, nil, entries...)
	// rawArchive's manifest has no volumes; write the archive again with one.
	m, err := json.Marshal(archiveManifest{Version: manifestVersion, Volumes: vols})
	if err != nil {
		t.Fatal(err)
	}
	entries = append(entries, rawEntry{tar.Header{Name: manifestPath, Typeflag: tar.TypeReg, Mode: 0o600}, string(m)})
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := e.hdr
		h.Size = int64(len(e.body))
		h.Format = tar.FormatPAX
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A restore spools only the volumes it was asked for, and never writes a
// volume's files into the project.
func TestExtractDivertsVolumes(t *testing.T) {
	f, _ := newFS(t)
	p := volumeArchive(t, f, nil,
		rawEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: ".windlass/volumes/stray", Mode: 0o644}, body: "not a volume's"})
	dst := t.TempDir()
	var spool bytes.Buffer
	if _, err := extractArchive(context.Background(), p, dst, io.Discard, volumeSpool{&spool, map[string]bool{"uploads": true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, ".windlass", "volumes")); !os.IsNotExist(err) {
		t.Fatalf("volume files reached the project: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "compose.yaml")); err != nil || string(b) != "restored" { // #nosec G304 -- a test temp dir
		t.Fatalf("compose.yaml = %q, %v", b, err)
	}
	_, bodies := readTar(t, spool.Bytes())
	if len(bodies) != 2 || bodies[".windlass/volumes/uploads/a.jpg"] != "image" {
		t.Fatalf("spool = %v, want uploads alone", bodies)
	}

	bad := volumeArchive(t, f, nil, rawEntry{hdr: tar.Header{Typeflag: tar.TypeReg, Name: "compose.override.yaml", Mode: 0o644,
		PAXRecords: map[string]string{volumeRecord: "uploads"}}, body: "x"})
	if _, err := extractArchive(context.Background(), bad, t.TempDir(), io.Discard, volumeSpool{w: io.Discard}); err == nil {
		t.Fatal("a volume entry outside its volume passed")
	}
}

func TestPlanVolumes(t *testing.T) {
	m := archiveManifest{Volumes: []archivedVolume{
		{Key: "uploads", Name: "app_uploads", Status: agent.VolumeIncluded, Size: 5},
		{Key: "db", Name: "app_db", Status: agent.VolumeFailed, Reason: "file changed"},
	}}
	if got, err := planVolumes(m, []string{"uploads"}); err != nil || len(got) != 1 || got[0].Name != "app_uploads" {
		t.Fatalf("plan = %v, %v", got, err)
	}
	for _, keys := range [][]string{{"db"}, {"missing"}, {"uploads", "uploads"}} {
		if _, err := planVolumes(m, keys); err == nil {
			t.Errorf("%v: no error", keys)
		}
	}
	if got, err := planVolumes(m, nil); err != nil || got != nil {
		t.Fatalf("no keys = %v, %v", got, err)
	}
}

// Without Docker a volume cannot be put back, so the restore refuses before
// it changes the project.
func TestRestoreVolumesWithoutDockerChangesNothing(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("live"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := volumeArchive(t, f, []archivedVolume{{Key: "uploads", Name: "app_uploads", Status: agent.VolumeIncluded, Size: 5}})
	if err := f.RestoreProject(ctx, "app", p, []string{"uploads"}); err == nil || !strings.Contains(err.Error(), "before changing anything") {
		t.Fatalf("restore = %v, want a refusal", err)
	}
	if got, _ := f.ReadFile(ctx, "app", "compose.yaml"); string(got) != "live" {
		t.Fatalf("compose.yaml = %q", got)
	}
	// Asking for no volumes restores the files alone, as before.
	if err := f.RestoreProject(ctx, "app", p, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.ReadFile(ctx, "app", "compose.yaml"); string(got) != "restored" {
		t.Fatalf("compose.yaml = %q", got)
	}
	if _, err := f.ReadFile(ctx, "app", ".windlass/volumes/uploads/a.jpg"); err == nil {
		t.Fatal("a volume's file reached the project")
	}
}

// Without Docker each volume is recorded as failed, with why, and the rest
// of the backup is taken; a project file under .windlass/volumes is not
// archived, as it would read back as a volume's.
func TestArchiveVolumesWithoutDocker(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"compose.yaml": "x", ".windlass/volumes/uploads/a.jpg": "stale"} {
		if err := f.WriteFile(ctx, "app", name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{Volumes: []agent.ArchiveVolume{{Key: "uploads", Name: "app_uploads"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Volumes) != 1 || info.Volumes[0].Status != agent.VolumeFailed || !strings.Contains(info.Volumes[0].Reason, "Docker") {
		t.Fatalf("volumes = %+v", info.Volumes)
	}
	hdrs, _ := readArchive(t, info.Path)
	if _, ok := hdrs["compose.yaml"]; !ok {
		t.Fatal("compose.yaml missing")
	}
	for name := range hdrs {
		if strings.HasPrefix(name, ".windlass/volumes") {
			t.Fatalf("archive holds %s", name)
		}
	}
	if _, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{Volumes: []agent.ArchiveVolume{{Key: "../x", Name: "app_x"}}}); err == nil {
		t.Fatal("a bad volume key passed")
	}
}

// The scripts that move a volume's contents aside and back run under
// busybox in the helper; any POSIX sh with GNU stat runs them the same, so
// they are tried here on a temp dir standing for the mount.
func TestVolumeScripts(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	run := func(script, hold string) error {
		cmd := exec.Command("sh", "-c", strings.ReplaceAll(script, helperMount, dir), "sh", hold) // #nosec G204 -- the package's own scripts on a temp dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s", out)
		}
		return err
	}
	files := map[string]string{"a": "1", ".hidden": "2", "..odd": "3", "sub/b": "4"}
	for name, body := range files {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o750); err != nil { // #nosec G302 -- a directory; back must restore this mode
		t.Fatal(err)
	}
	hold := ".windlass-replaced-t"
	if err := run(volumeAside, hold); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 2 {
		t.Fatalf("after aside the volume holds %d entries, want the hold and its record", len(left))
	}
	// A second aside with the same name must refuse rather than nest.
	if err := run(volumeAside, hold); err == nil {
		t.Fatal("a second aside passed")
	}
	// The restore's copy lands, then fails: back puts the old contents back.
	if err := os.WriteFile(filepath.Join(dir, "new"), []byte("n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil { // #nosec G302 -- a test directory; the mode back must undo
		t.Fatal(err)
	}
	if err := run(volumeBack, hold); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != body { // #nosec G304 -- a test temp dir
			t.Fatalf("%s = %q, %v", name, b, err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 4 {
		t.Fatalf("after back the volume holds %d entries, want 4", len(entries))
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o750 {
		t.Fatalf("mode = %o, want 750 back", st.Mode().Perm())
	}
	// Aside then drop leaves only what the restore copied in.
	if err := run(volumeAside, hold); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new"), []byte("n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(volumeDrop, hold); err != nil {
		t.Fatal(err)
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "new" {
		t.Fatalf("after drop the volume holds %v", entries)
	}
}

// An aside that stopped part way leaves some old contents in the hold and
// the rest in place. unaside must put them together and delete nothing;
// back, which assumes a copy began, would delete what was never moved.
func TestVolumeUnaside(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	hold := ".windlass-replaced-t"
	partAside := func(t *testing.T) string {
		dir := t.TempDir()
		for _, name := range []string{"a", "b", ".c"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(filepath.Join(dir, hold), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, hold+".root"), []byte("0 0 755\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "a"), filepath.Join(dir, hold, "a")); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	run := func(dir, script string) error {
		return exec.Command("sh", "-c", strings.ReplaceAll(script, helperMount, dir), "sh", hold).Run() // #nosec G204 -- the package's own scripts on a temp dir
	}
	names := func(dir string) []string {
		entries, _ := os.ReadDir(dir)
		var out []string
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}

	dir := partAside(t)
	if err := run(dir, volumeUnaside); err != nil {
		t.Fatal(err)
	}
	if got := names(dir); !slices.Equal(got, []string{".c", "a", "b"}) {
		t.Fatalf("after unaside the volume holds %v", got)
	}

	// The harness sees the defect: back on the same state loses b and .c.
	dir = partAside(t)
	_ = run(dir, volumeBack)
	if got := names(dir); slices.Contains(got, "b") {
		t.Fatalf("back kept b (%v); this test no longer shows why unaside exists", got)
	}

	// An aside whose hold was never made: unaside passes and keeps all.
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(dir, volumeUnaside); err != nil {
		t.Fatal(err)
	}
	if got := names(dir); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("unaside without a hold left %v", got)
	}
}

func TestVolumeLeftover(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	run := func() error {
		return exec.Command("sh", "-c", strings.ReplaceAll(volumeLeftover, helperMount, dir)).Run() // #nosec G204 -- the package's own script on a temp dir
	}
	if err := os.WriteFile(filepath.Join(dir, "a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("a clean volume: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, volumeHoldPrefix+"abc"), 0o750); err != nil {
		t.Fatal(err)
	}
	var ee *exec.ExitError
	if err := run(); !errors.As(err, &ee) || ee.ExitCode() != 4 {
		t.Fatalf("a volume with a leftover hold: %v, want exit 4", err)
	}
}

func TestHumanBytesMatchesTheUI(t *testing.T) {
	for b, want := range map[uint64]string{
		0:               "0 B",
		512:             "512 B",
		1536:            "1.5 KiB",
		512 << 20:       "512 MiB",
		3 << 29:         "1.5 GiB",
		17 << 29:        "8.5 GiB",
		150 << 30:       "150 GiB",
		2057 << 30 / 10: "206 GiB",
		1280:            "1.3 KiB",
		201 << 29:       "101 GiB",
		2 << 40:         "2.0 TiB",
		2048 << 40:      "2048 TiB",
	} {
		if got := humanBytes(b); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", b, got, want)
		}
	}
}
