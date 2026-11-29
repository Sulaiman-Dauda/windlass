package local

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/windlass-dev/windlass/internal/agent"
)

// backupsDir defaults to a sibling of the projects dir.
func (l *Local) backupsDir() string {
	return filepath.Join(filepath.Dir(l.cfg.ProjectsDir), "backups")
}

func (f fsLocal) BackupsDir(ctx context.Context) (string, error) {
	dir := f.l.backupsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// inBackupsDir returns the cleaned path if it names a file inside the
// backups dir.
func (f fsLocal) inBackupsDir(path string) (string, error) {
	clean := filepath.Clean(path)
	if !strings.HasPrefix(clean, f.l.backupsDir()+string(filepath.Separator)) {
		return "", fmt.Errorf("archive outside backups dir: %s", path)
	}
	return clean, nil
}

func (f fsLocal) RemoveArchive(ctx context.Context, archivePath string) error {
	clean, err := f.inBackupsDir(archivePath)
	if err != nil {
		return err
	}
	err = os.Remove(clean)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// spoolPrefix starts every SpoolFile name.
const spoolPrefix = ".windlass-spool-"

// leftoverAge is how old a .windlass- temp file in the backups dir must be
// before it counts as a crash's orphan. A spool is in use from the start of
// its dump to the end of its archive; six hours is far beyond both.
const leftoverAge = 6 * time.Hour

// removeLeftovers deletes spool and archive temp files a crash left in the
// backups dir; a spooled dump can run to gigabytes. It runs at startup and
// before each spool, and spares recent files in case another process is
// mid-backup on the same data dir.
func (l *Local) removeLeftovers() {
	dir := l.backupsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), ".windlass-") {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > leftoverAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// SpoolFile writes r to a private temp file in the backups dir. The name
// starts with .windlass-spool- so a file left by a crash is plainly ours.
func (f fsLocal) SpoolFile(ctx context.Context, r io.Reader) (string, int64, error) {
	backups := f.l.backupsDir()
	if err := os.MkdirAll(backups, 0o700); err != nil {
		return "", 0, err
	}
	f.l.removeLeftovers()
	out, err := os.CreateTemp(backups, spoolPrefix+"*")
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(out, ctxReader{ctx, r})
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(out.Name())
		return "", 0, err
	}
	return out.Name(), n, nil
}

// ctxReader stops a copy once its context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (f fsLocal) ArchiveProject(ctx context.Context, project string, extraFiles map[string]string) (agent.ArchiveInfo, error) {
	dir, err := f.projectDir(project)
	if err != nil {
		return agent.ArchiveInfo{}, err
	}
	if _, err := os.Stat(dir); err != nil {
		return agent.ArchiveInfo{}, fmt.Errorf("project dir: %w", err)
	}

	backups := f.l.backupsDir()
	if err := os.MkdirAll(backups, 0o700); err != nil {
		return agent.ArchiveInfo{}, err
	}
	nonce := make([]byte, 6)
	if _, err := rand.Read(nonce); err != nil {
		return agent.ArchiveInfo{}, fmt.Errorf("backup filename: %w", err)
	}
	name := fmt.Sprintf("%s-%s-%s.tar.gz", project, time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(nonce))
	dest := filepath.Join(backups, name)

	out, err := os.CreateTemp(backups, ".windlass-*")
	if err != nil {
		return agent.ArchiveInfo{}, err
	}
	tmpName := out.Name()
	defer os.Remove(tmpName)

	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)

	walkErr := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if _, replaced := extraFiles[filepath.ToSlash(rel)]; replaced {
			return nil
		}
		// .windlass/backup holds the dump a restore extracted. It is never
		// archived again: a new backup's dump comes only from extraFiles,
		// so an archive cannot carry an old dump its record says it lacks.
		if info.IsDir() && filepath.ToSlash(rel) == agent.BackupStagingDir {
			return filepath.SkipDir
		}
		// Skip git internals: backups capture the deployable state, and a
		// git project re-syncs its history from the remote.
		if info.IsDir() && info.Name() == ".git" {
			return filepath.SkipDir
		}
		// A socket, pipe or device holds no data a restore could give back,
		// and FileInfoHeader refuses a socket outright, failing the backup.
		var link string
		switch mode := info.Mode(); {
		case mode&os.ModeSymlink != 0:
			if link, err = os.Readlink(path); err != nil {
				return err
			}
		case !mode.IsDir() && !mode.IsRegular():
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			src, err := os.Open(path)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, src)
			src.Close()
			return err
		}
		return nil
	})
	if walkErr == nil {
		for name, src := range extraFiles {
			if walkErr = f.addExtra(tw, name, src); walkErr != nil {
				break
			}
		}
	}

	if err := tw.Close(); err != nil && walkErr == nil {
		walkErr = err
	}
	if err := gz.Close(); err != nil && walkErr == nil {
		walkErr = err
	}
	if err := out.Close(); err != nil && walkErr == nil {
		walkErr = err
	}
	if walkErr != nil {
		return agent.ArchiveInfo{}, walkErr
	}

	if err := os.Rename(tmpName, dest); err != nil {
		return agent.ArchiveInfo{}, err
	}
	st, err := os.Stat(dest)
	if err != nil {
		return agent.ArchiveInfo{}, err
	}
	return agent.ArchiveInfo{Path: dest, Size: st.Size()}, nil
}

// addExtra writes the spooled file src into the archive as name. src must be
// a regular file inside the backups dir, so a caller cannot pull another
// file on the node into a backup.
func (f fsLocal) addExtra(tw *tar.Writer, name, src string) error {
	clean := filepath.Clean(filepath.FromSlash(name))
	if filepath.IsAbs(clean) || clean == "." || clean == ".." ||
		strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("invalid extra archive path %q", name)
	}
	path, err := f.inBackupsDir(src)
	if err != nil {
		return err
	}
	if filepath.Dir(path) != f.l.backupsDir() || !strings.HasPrefix(filepath.Base(path), spoolPrefix) {
		return fmt.Errorf("extra archive file %q is not a spooled file", name)
	}
	// Lstat first, so a link planted in the backups dir is refused rather
	// than followed.
	if st, err := os.Lstat(path); err != nil {
		return err
	} else if !st.Mode().IsRegular() {
		return fmt.Errorf("extra archive file %q is not a regular file", name)
	}
	in, err := os.Open(path) // #nosec G304 -- path is checked above to be a spool file in the backups dir
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	hdr := &tar.Header{
		Name: filepath.ToSlash(clean), Mode: 0o600, Size: st.Size(),
		ModTime: time.Now().UTC(), Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, io.LimitReader(in, st.Size()))
	return err
}

func (f fsLocal) RestoreProject(ctx context.Context, project, archivePath string) error {
	dir, err := f.projectDir(project)
	if err != nil {
		return err
	}
	// Only archives from our backups dir are accepted.
	backups := f.l.backupsDir()
	clean := filepath.Clean(archivePath)
	if !strings.HasPrefix(clean, backups+string(filepath.Separator)) {
		return fmt.Errorf("archive outside backups dir: %s", archivePath)
	}

	// Extract to a staging dir first so a corrupt archive can't leave a
	// half-restored project.
	staging, err := os.MkdirTemp(filepath.Dir(dir), ".windlass-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	// Checked before a long extraction as well as just before the swap.
	if err := checkRemovable(ctx, dir); err != nil {
		return err
	}
	if err := extractArchive(ctx, clean, staging); err != nil {
		return err
	}
	return swapDir(staging, dir)
}

// extractArchive unpacks the archive at src into the empty dir dst. Every
// write goes through a root on dst and symlinks are made last, so no entry
// can be written through a link, wherever it points.
func extractArchive(ctx context.Context, src, dst string) error {
	in, err := os.Open(src) // #nosec G304 -- the caller checks src is in the backups dir
	if err != nil {
		return err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	defer gz.Close()
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()

	tr := tar.NewReader(ctxReader{ctx, gz})
	var links []*tar.Header
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("archive contains invalid path %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(rel, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := extractFile(root, rel, hdr, tr); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// Archives made before v0.64 wrote every link with an empty
			// target, so there is nothing to give back for those.
			if hdr.Linkname != "" {
				links = append(links, hdr)
			}
		default:
			// ArchiveProject writes no hard links, and a pipe or device
			// holds no data; neither is created.
		}
	}
	// A link under another link of the archive would be made through it,
	// and two links of one name would leave the last; neither comes from
	// ArchiveProject, so either means the archive is not ours.
	names := map[string]bool{}
	for _, hdr := range links {
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if names[rel] {
			return fmt.Errorf("archive has two links at %q", hdr.Name)
		}
		names[rel] = true
	}
	for _, hdr := range links {
		for up := filepath.Dir(filepath.Clean(filepath.FromSlash(hdr.Name))); up != "."; up = filepath.Dir(up) {
			if names[up] {
				return fmt.Errorf("archive has link %q inside link %q", hdr.Name, filepath.ToSlash(up))
			}
		}
	}
	for _, hdr := range links {
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if err := root.MkdirAll(filepath.Dir(rel), 0o750); err != nil {
			return err
		}
		if err := root.Symlink(hdr.Linkname, rel); err != nil {
			return err
		}
	}
	return nil
}

// extractFile writes one regular file of hdr.Size bytes. A file over the
// archive's remaining length fails rather than restoring short.
func extractFile(root *os.Root, rel string, hdr *tar.Header, r io.Reader) error {
	if err := root.MkdirAll(filepath.Dir(rel), 0o750); err != nil {
		return err
	}
	w, err := root.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode)&0o777)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(w, r, hdr.Size); err != nil {
		_ = w.Close()
		return fmt.Errorf("restore %s: %w", hdr.Name, err)
	}
	return w.Close()
}

// swapDir puts staging in place of dir. The old dir is moved aside first and
// only deleted once staging is in place, so a failure part way leaves the
// project as it was rather than half deleted.
func swapDir(staging, dir string) error {
	if err := checkRemovable(context.Background(), dir); err != nil {
		return err
	}
	var hold, old string
	if _, err := os.Lstat(dir); err == nil {
		hold, err = os.MkdirTemp(filepath.Dir(dir), ".windlass-replaced-*")
		if err != nil {
			return err
		}
		old = filepath.Join(hold, filepath.Base(dir))
		if err := os.Rename(dir, old); err != nil {
			_ = os.Remove(hold)
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(staging, dir); err != nil {
		if old != "" {
			if rerr := os.Rename(old, dir); rerr != nil {
				return fmt.Errorf("%w; the project's files are now at %s", err, old)
			}
			_ = os.Remove(hold)
		}
		return err
	}
	if hold != "" {
		if err := os.RemoveAll(hold); err != nil {
			return fmt.Errorf("%w: %s: %w", agent.ErrRestoreLeftover, hold, err)
		}
	}
	return nil
}

// mountsUnder returns the mount points at or inside dir, from
// /proc/self/mountinfo, relative to dir ("." for dir itself). mountinfo
// lists real paths, so dir is resolved first: /home is a link on Fedora
// Atomic.
func mountsUnder(dir string) (map[string]bool, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("read mounts: %w", err)
	}
	mounts := map[string]bool{}
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		mp := unescapeMountPath(f[4])
		if mp == real || strings.HasPrefix(mp, real+"/") {
			rel, _ := filepath.Rel(real, mp)
			mounts[rel] = true
		}
	}
	return mounts, nil
}

// unescapeMountPath undoes the octal escapes (\040 for a space) mountinfo
// uses in paths.
func unescapeMountPath(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// checkRemovable refuses a restore before anything moves when the project
// holds files this process cannot delete, such as a database directory a
// container owns. Moving such a directory aside would let the next deploy
// start that database on an empty directory. It catches a directory it
// cannot write, another user's file in a sticky directory, and a mount
// point; an immutable file still gets past it, to ErrRestoreLeftover.
func checkRemovable(ctx context.Context, dir string) error {
	var top unix.Stat_t
	if err := unix.Lstat(dir, &top); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	mounts, err := mountsUnder(dir)
	if err != nil {
		return err
	}
	if mounts["."] {
		return errors.New("stopped before changing anything: the project directory is a mount, which Windlass cannot replace")
	}
	euid := uint32(os.Geteuid()) // #nosec G115 -- a uid fits in 32 bits
	var stuck []string
	note := func(path string) error {
		rel, _ := filepath.Rel(dir, path)
		stuck = append(stuck, rel)
		if len(stuck) == 3 {
			return filepath.SkipAll
		}
		return nil
	}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A file a running app deleted mid-walk is no obstacle.
		if err != nil && os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			if e := note(path); e != nil {
				return e
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return note(path)
		}
		rel, _ := filepath.Rel(dir, path)
		// Deleting through a mount would empty its source, outside the
		// project, and still fail on the mount point. A bind mount of the
		// same filesystem keeps the device, so mountinfo is read as well.
		if st.Dev != top.Dev || mounts[rel] {
			if e := note(path); e != nil {
				return e
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if unix.Access(path, unix.R_OK|unix.W_OK|unix.X_OK) != nil {
				if e := note(path); e != nil {
					return e
				}
				return filepath.SkipDir
			}
			// In a sticky directory only the owner of an entry, or of the
			// directory, may delete it.
			if euid != 0 && st.Mode&unix.S_ISVTX != 0 && st.Uid != euid {
				entries, err := os.ReadDir(path)
				if os.IsNotExist(err) {
					return nil
				}
				if err != nil {
					return note(path)
				}
				for _, e := range entries {
					var es unix.Stat_t
					child := filepath.Join(path, e.Name())
					if unix.Lstat(child, &es) == nil && es.Uid != euid {
						if err := note(child); err != nil {
							return err
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, filepath.SkipAll) {
		return err
	}
	if len(stuck) > 0 {
		return fmt.Errorf("stopped before changing anything: Windlass cannot delete %s in the project; a container may own it, or it is a mount", strings.Join(stuck, ", "))
	}
	return nil
}
