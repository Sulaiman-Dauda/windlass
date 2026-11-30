package local

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/windlass-dev/windlass/internal/agent"
)

// encryptedBackup archives a small project to a fresh age key and returns
// the archive and the key.
func encryptedBackup(t *testing.T, f fsLocal) (agent.ArchiveInfo, *age.X25519Identity) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", "compose.yaml", []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "app", ".env", []byte("SECRET=plain-text-marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{Recipients: []string{id.Recipient().String()}})
	if err != nil {
		t.Fatal(err)
	}
	return info, id
}

func noDecryptLeft(t *testing.T, f fsLocal) {
	t.Helper()
	entries, err := os.ReadDir(f.l.backupsDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), decryptPrefix) {
			t.Fatalf("decrypted archive left behind: %s", e.Name())
		}
	}
}

func TestEncryptedArchiveRoundTrip(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	info, id := encryptedBackup(t, f)

	if !strings.HasSuffix(info.Path, ".tar.gz.age") {
		t.Fatalf("path = %s", info.Path)
	}
	raw, err := os.ReadFile(filepath.Clean(info.Path))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), "age-encryption.org/v1\n") || strings.Contains(string(raw), "plain-text-marker") {
		t.Fatal("archive on disk is not an age file, or holds the plaintext")
	}
	if sum, err := f.ArchiveSHA256(ctx, info.Path); err != nil || sum != info.SHA256 {
		t.Fatalf("SHA-256 of the file = %s, %v; recorded %s", sum, err, info.SHA256)
	}

	if err := f.WriteFile(ctx, "app", ".env", []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plain, err := f.DecryptArchive(ctx, info.Path, "# a comment age-keygen writes\n"+id.String()+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "app", plain, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveArchive(ctx, plain); err != nil {
		t.Fatal(err)
	}
	if got, err := f.ReadFile(ctx, "app", ".env"); err != nil || string(got) != "SECRET=plain-text-marker\n" {
		t.Fatalf(".env after restore = %q, %v", got, err)
	}
	noDecryptLeft(t, f)
}

// What the docs tell an operator to do without Windlass: age -d, then tar.
func TestEncryptedArchiveOpensByHand(t *testing.T) {
	f, _ := newFS(t)
	info, id := encryptedBackup(t, f)
	in, err := os.Open(filepath.Clean(info.Path))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	r, err := age.Decrypt(in, id)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == ".env" {
			body, _ := io.ReadAll(tr)
			found = string(body) == "SECRET=plain-text-marker\n"
		}
	}
	if !found {
		t.Fatal(".env not in the decrypted tar")
	}
}

func TestDecryptRefusesATamperedArchive(t *testing.T) {
	for _, where := range []string{"middle", "end", "cut"} {
		t.Run(where, func(t *testing.T) {
			f, _ := newFS(t)
			ctx := context.Background()
			info, id := encryptedBackup(t, f)
			raw, err := os.ReadFile(filepath.Clean(info.Path))
			if err != nil {
				t.Fatal(err)
			}
			switch where {
			case "middle":
				raw[len(raw)/2] ^= 1
			case "end":
				raw[len(raw)-1] ^= 1
			case "cut":
				raw = raw[:len(raw)-20]
			}
			if err := os.WriteFile(filepath.Clean(info.Path), raw, 0o600); err != nil { // #nosec G703 -- a test temp dir
				t.Fatal(err)
			}
			if _, err := f.DecryptArchive(ctx, info.Path, id.String()); err == nil ||
				errors.Is(err, agent.ErrWrongKey) {
				t.Fatalf("DecryptArchive of a tampered archive = %v", err)
			}
			noDecryptLeft(t, f)
		})
	}
}

func TestDecryptRefusesTheWrongKey(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	info, _ := encryptedBackup(t, f)
	other, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.DecryptArchive(ctx, info.Path, other.String()); !errors.Is(err, agent.ErrWrongKey) {
		t.Fatalf("wrong key = %v", err)
	}
	bad := "AGE-SECRET-KEY-1NOTAREALKEYBUTLONGENOUGHTOLOOKLIKEONE"
	if _, err := f.DecryptArchive(ctx, info.Path, bad); !errors.Is(err, agent.ErrNotAKey) || strings.Contains(err.Error(), "NOTAREAL") {
		t.Fatalf("not a key = %v", err)
	}
	noDecryptLeft(t, f)
}

func TestArchiveRefusesABadRecipient(t *testing.T) {
	f, _ := newFS(t)
	ctx := context.Background()
	if _, err := f.EnsureProject(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ArchiveProject(ctx, "app", agent.ArchiveReq{Recipients: []string{"age1nope"}}); err == nil {
		t.Fatal("archive to a bad recipient succeeded")
	}
	entries, _ := os.ReadDir(f.l.backupsDir())
	if len(entries) != 0 {
		t.Fatalf("left in backups dir: %v", entries)
	}
}

// fullDisk takes limit bytes, then fails as a full disk does.
type fullDisk struct{ limit int }

func (d *fullDisk) Write(p []byte) (int, error) {
	if len(p) > d.limit {
		n := d.limit
		d.limit = 0
		return n, errors.New("no space left on device")
	}
	d.limit -= len(p)
	return len(p), nil
}

// A disk that fills during decrypt is reported as the disk, not as a
// changed archive; a changed archive still says so.
func TestDecryptBlamesAFullDiskNotTheArchive(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	var sealed strings.Builder
	w, err := age.Encrypt(&sealed, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(w, strings.NewReader(strings.Repeat("backup bytes ", 20000))); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	open := func(raw string) io.Reader {
		t.Helper()
		r, err := age.Decrypt(strings.NewReader(raw), id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	ctx := context.Background()

	err = copyDecrypted(ctx, &fullDisk{limit: 70000}, open(sealed.String()))
	if !errors.Is(err, errDecryptWrite) || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("full disk: %v", err)
	}

	raw := []byte(sealed.String())
	raw[len(raw)-40] ^= 1
	err = copyDecrypted(ctx, io.Discard, open(string(raw)))
	if err == nil || errors.Is(err, errDecryptWrite) {
		t.Fatalf("changed archive: %v", err)
	}
	if err := copyDecrypted(ctx, io.Discard, open(sealed.String())); err != nil {
		t.Fatalf("good archive: %v", err)
	}
}
