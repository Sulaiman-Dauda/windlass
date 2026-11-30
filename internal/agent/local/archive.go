package local

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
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

// manifestPath is the archive's record of what it copied through Docker and
// what it left out. It sits under agent.BackupStagingDir, so it is never
// archived again from a project a restore unpacked it into.
const manifestPath = agent.BackupStagingDir + "/manifest.json"

// manifestVersion 2 marks archives that hold symlink targets, owned paths
// and a manifest. Archives without one are version 1.
const manifestVersion = 2

// ownedRecord is the PAX record on every entry copied through Docker, so a
// restore knows to give it back with its owner.
const ownedRecord = "WINDLASS.owned"

type archiveManifest struct {
	Version int                 `json:"version"`
	Owned   []string            `json:"owned,omitempty"`
	Skipped []agent.SkippedPath `json:"skipped,omitempty"`
}

// cleanRel validates a project-relative slash path.
func cleanRel(p string) (string, error) {
	clean := path.Clean(filepath.ToSlash(p))
	if clean == "." || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("invalid project path %q", p)
	}
	return clean, nil
}

func (f fsLocal) ArchiveProject(ctx context.Context, project string, req agent.ArchiveReq) (agent.ArchiveInfo, error) {
	dir, err := f.projectDir(project)
	if err != nil {
		return agent.ArchiveInfo{}, err
	}
	if _, err := os.Stat(dir); err != nil {
		return agent.ArchiveInfo{}, fmt.Errorf("project dir: %w", err)
	}
	skip := map[string]string{}
	for p, reason := range req.Skip {
		clean, err := cleanRel(p)
		if err != nil {
			return agent.ArchiveInfo{}, err
		}
		skip[clean] = reason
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

	// Files are opened through root: a container can swap a file for a
	// symlink between the walk's lstat and the open, and root refuses a link
	// that leads out of the project.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return agent.ArchiveInfo{}, err
	}
	defer root.Close()

	var info agent.ArchiveInfo
	var unreadable []string
	walkErr := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		slash := filepath.ToSlash(rel)
		// Walk reads a directory before it calls back for it, so one this
		// user cannot read arrives as an error. It is copied through Docker
		// after the walk, unless it is to be skipped anyway.
		if err != nil {
			if fi == nil || !fi.IsDir() || !errors.Is(err, fs.ErrPermission) || rel == "." {
				return err
			}
			if slash == agent.BackupStagingDir || fi.Name() == ".git" {
				return filepath.SkipDir
			}
			if reason, ok := skip[slash]; ok {
				info.Skipped = append(info.Skipped, agent.SkippedPath{Path: slash, Kind: agent.SkipRequested, Reason: reason})
			} else {
				unreadable = append(unreadable, slash)
			}
			return filepath.SkipDir
		}
		if rel == "." {
			return nil
		}
		if _, replaced := req.ExtraFiles[slash]; replaced {
			return nil
		}
		if reason, ok := skip[slash]; ok {
			info.Skipped = append(info.Skipped, agent.SkippedPath{Path: slash, Kind: agent.SkipRequested, Reason: reason})
			return skipEntry(fi)
		}
		// .windlass/backup holds the dump a restore extracted. It is never
		// archived again: a new backup's dump comes only from extraFiles,
		// so an archive cannot carry an old dump its record says it lacks.
		if fi.IsDir() && slash == agent.BackupStagingDir {
			return filepath.SkipDir
		}
		// Skip git internals: backups capture the deployable state, and a
		// git project re-syncs its history from the remote.
		if fi.IsDir() && fi.Name() == ".git" {
			return filepath.SkipDir
		}
		// A path this user cannot read is copied through Docker after the
		// walk. Checked before its header is written, so it is not archived
		// twice.
		if fi.IsDir() && unix.Access(p, unix.R_OK|unix.X_OK) != nil {
			unreadable = append(unreadable, slash)
			return filepath.SkipDir
		}
		// A socket, pipe or device holds no data a restore could give back,
		// and FileInfoHeader refuses a socket outright, failing the backup.
		var link string
		var src *os.File
		switch mode := fi.Mode(); {
		case mode&os.ModeSymlink != 0:
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		case mode.IsRegular():
			if src, err = root.Open(rel); os.IsPermission(err) {
				unreadable = append(unreadable, slash)
				return nil
			} else if err != nil {
				return err
			}
			defer src.Close()
		case !mode.IsDir():
			return nil
		}
		hdr, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			return err
		}
		hdr.Name = slash
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if src != nil {
			_, err = io.CopyN(tw, src, hdr.Size)
			return err
		}
		return nil
	})
	if walkErr == nil && len(unreadable) > 0 {
		var owned []agent.SkippedPath
		info.Owned, owned, walkErr = f.archiveOwned(ctx, tw, dir, unreadable)
		info.Skipped = append(info.Skipped, owned...)
	}
	if walkErr == nil {
		for name, src := range req.ExtraFiles {
			if walkErr = f.addExtra(tw, name, src); walkErr != nil {
				break
			}
		}
	}
	if walkErr == nil {
		walkErr = writeManifest(tw, archiveManifest{
			Version: manifestVersion, Owned: info.Owned, Skipped: info.Skipped,
		})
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
	info.Path, info.Size = dest, st.Size()
	return info, nil
}

// skipEntry is the walk's answer for a path it leaves out.
func skipEntry(fi os.FileInfo) error {
	if fi.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

// archiveOwned copies the paths this user cannot read into tw through the
// Docker file helper, keeping their owners and modes. When the helper cannot
// run, each path is returned as skipped, with why, rather than failing the
// whole backup.
func (f fsLocal) archiveOwned(ctx context.Context, tw *tar.Writer, dir string, rels []string) ([]string, []agent.SkippedPath, error) {
	h, err := f.l.newFileHelper(ctx, dir, true, nil)
	if err != nil {
		if !errors.Is(err, errNoHelper) {
			return nil, nil, err
		}
		reason := "Windlass cannot read it and could not copy it through Docker: " + err.Error()
		skipped := make([]agent.SkippedPath, 0, len(rels))
		for _, rel := range rels {
			skipped = append(skipped, agent.SkippedPath{Path: rel, Kind: agent.SkipUnreadable, Reason: reason})
		}
		return nil, skipped, nil
	}
	defer h.close()
	for _, rel := range rels {
		if err := copyOwned(ctx, h, tw, rel); err != nil {
			return nil, nil, err
		}
	}
	return rels, nil, nil
}

// copyOwned appends the tree at rel, read through h, to tw under rel.
func copyOwned(ctx context.Context, h *fileHelper, tw *tar.Writer, rel string) error {
	rc, err := h.copyOut(ctx, rel)
	if err != nil {
		return err
	}
	defer rc.Close()
	parent := path.Dir(rel)
	tr := tar.NewReader(ctxReader{ctx, rc})
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("copy %s through Docker: %w", rel, err)
		}
		name := path.Join(parent, path.Clean(hdr.Name))
		if name != rel && !strings.HasPrefix(name, rel+"/") {
			return fmt.Errorf("copy %s through Docker: unexpected entry %q", rel, hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
		case tar.TypeLink:
			hdr.Linkname = path.Join(parent, path.Clean(hdr.Linkname))
		default:
			continue
		}
		out := &tar.Header{
			Typeflag: hdr.Typeflag, Name: name, Linkname: hdr.Linkname,
			Size: hdr.Size, Mode: hdr.Mode, Uid: hdr.Uid, Gid: hdr.Gid,
			ModTime:    hdr.ModTime,
			PAXRecords: map[string]string{ownedRecord: "1"},
			Format:     tar.FormatPAX,
		}
		if hdr.Typeflag != tar.TypeReg {
			out.Size = 0
		}
		if err := tw.WriteHeader(out); err != nil {
			return err
		}
		if out.Size > 0 {
			if _, err := io.CopyN(tw, tr, out.Size); err != nil {
				return fmt.Errorf("copy %s through Docker: %w", name, err)
			}
		}
	}
}

func writeManifest(tw *tar.Writer, m archiveManifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: manifestPath, Mode: 0o600, Size: int64(len(data)),
		ModTime: time.Now().UTC(), Typeflag: tar.TypeReg,
	}); err != nil {
		return err
	}
	_, err = tw.Write(data)
	return err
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
	parent := filepath.Dir(dir)

	// Checked before a long extraction as well as just before the swap.
	if err := f.checkRemovable(ctx, dir); err != nil {
		return err
	}
	// Extract to a staging dir first so a corrupt archive can't leave a
	// half-restored project.
	staging, err := os.MkdirTemp(parent, ".windlass-restore-*")
	if err != nil {
		return err
	}
	keepStaging := false
	defer func() {
		if !keepStaging {
			_ = f.removeTree(context.WithoutCancel(ctx), parent, staging)
		}
	}()
	owned, err := os.CreateTemp(backups, ".windlass-owned-*")
	if err != nil {
		return err
	}
	defer os.Remove(owned.Name())
	hasOwned, err := extractArchive(ctx, clean, staging, owned)
	if cerr := owned.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if hasOwned {
		if err := f.restoreOwned(ctx, parent, staging, owned.Name()); err != nil {
			return err
		}
	}
	m, err := readManifest(staging)
	if err != nil {
		return err
	}
	carried, err := f.carrySkipped(ctx, parent, dir, staging, m.Skipped)
	if err != nil {
		return err
	}
	if err := f.swapDir(ctx, staging, dir); err != nil {
		if uerr := f.uncarry(ctx, parent, dir, staging, carried); uerr != nil {
			keepStaging = true
			return fmt.Errorf("%w; files kept from the project are now in %s: %w", err, staging, uerr)
		}
		return err
	}
	return nil
}

// restoreOwned copies the owned entries spooled at src into staging through
// the Docker file helper, which gives them back their owners and modes.
func (f fsLocal) restoreOwned(ctx context.Context, parent, staging, src string) error {
	in, err := os.Open(src) // #nosec G304 -- src is a temp file this restore created in the backups dir
	if err != nil {
		return err
	}
	defer in.Close()
	h, err := f.l.newFileHelper(ctx, parent, false, nil)
	if err != nil {
		return fmt.Errorf("stopped before changing anything: the backup holds files a container owns, which only Docker can put back: %w", err)
	}
	defer h.close()
	return h.copyIn(ctx, filepath.Base(staging), in)
}

// readManifest reads the manifest a restore unpacked into staging. An
// archive made before v0.64 has none.
func readManifest(staging string) (archiveManifest, error) {
	data, err := os.ReadFile(filepath.Join(staging, filepath.FromSlash(manifestPath))) // #nosec G304 -- a fixed name in the restore's own staging dir
	if os.IsNotExist(err) {
		return archiveManifest{Version: 1}, nil
	}
	if err != nil {
		return archiveManifest{}, err
	}
	var m archiveManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return archiveManifest{}, fmt.Errorf("archive manifest: %w", err)
	}
	return m, nil
}

// carrySkipped moves each path the backup left out from the live project
// into staging, so a restore keeps the database files its dump stands for
// instead of deleting them. It returns the paths it moved.
func (f fsLocal) carrySkipped(ctx context.Context, parent, dir, staging string, skipped []agent.SkippedPath) ([]string, error) {
	var carried []string
	for _, s := range skipped {
		rel, err := cleanRel(s.Path)
		if err != nil {
			return carried, err
		}
		from := filepath.Join(dir, filepath.FromSlash(rel))
		if _, err := os.Lstat(from); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return carried, err
		}
		to := filepath.Join(staging, filepath.FromSlash(rel))
		if _, err := os.Lstat(to); err == nil {
			return carried, fmt.Errorf("archive holds %s, which its manifest says it left out", rel)
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o750); err != nil {
			return carried, err
		}
		if err := f.move(ctx, parent, from, to); err != nil {
			return carried, fmt.Errorf("keep %s from the project: %w", rel, err)
		}
		carried = append(carried, rel)
	}
	return carried, nil
}

// uncarry moves carried paths back into the project after a failed swap.
func (f fsLocal) uncarry(ctx context.Context, parent, dir, staging string, carried []string) error {
	var errs []error
	for _, rel := range carried {
		from := filepath.Join(staging, filepath.FromSlash(rel))
		to := filepath.Join(dir, filepath.FromSlash(rel))
		errs = append(errs, f.move(context.WithoutCancel(ctx), parent, from, to))
	}
	return errors.Join(errs...)
}

// move renames from to to, both under parent, through the Docker file
// helper when this user may not: a directory another user owns cannot
// change parent without write access to it.
func (f fsLocal) move(ctx context.Context, parent, from, to string) error {
	err := os.Rename(from, to)
	if err == nil || !os.IsPermission(err) {
		return err
	}
	src, rerr := filepath.Rel(parent, from)
	if rerr != nil {
		return err
	}
	dst, rerr := filepath.Rel(parent, to)
	if rerr != nil {
		return err
	}
	if herr := f.l.helperMove(ctx, parent, filepath.ToSlash(src), filepath.ToSlash(dst)); herr != nil {
		return fmt.Errorf("%w; through Docker: %w", err, herr)
	}
	return nil
}

// removeTree deletes p, under parent, through the Docker file helper for
// whatever this user cannot delete itself.
func (f fsLocal) removeTree(ctx context.Context, parent, p string) error {
	err := os.RemoveAll(p)
	if err == nil {
		return nil
	}
	rel, rerr := filepath.Rel(parent, p)
	if rerr != nil {
		return err
	}
	if herr := f.l.helperRemove(ctx, parent, filepath.ToSlash(rel)); herr != nil {
		return fmt.Errorf("%w; through Docker: %w", err, herr)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		return fmt.Errorf("%s is still there after removing it through Docker", p)
	}
	return nil
}

// extractArchive unpacks the archive at src into the empty dir dst. Every
// write goes through a root on dst and symlinks are made last, so no entry
// can be written through a link, wherever it points. Entries the archive
// copied through Docker are written as a tar to owned instead, for the
// caller to put back with their owners; it reports whether there were any.
func extractArchive(ctx context.Context, src, dst string, owned io.Writer) (bool, error) {
	in, err := os.Open(src) // #nosec G304 -- the caller checks src is in the backups dir
	if err != nil {
		return false, err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return false, err
	}
	defer gz.Close()
	root, err := os.OpenRoot(dst)
	if err != nil {
		return false, err
	}
	defer root.Close()

	ow := tar.NewWriter(owned)
	hasOwned := false
	tr := tar.NewReader(ctxReader{ctx, gz})
	var links []*tar.Header
	// Docker writes owned entries as root and follows links on the way, so
	// none may sit under a link of the archive, owned or not.
	var ownedNames, ownedLinks []string
	for {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, err
		}
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false, fmt.Errorf("archive contains invalid path %q", hdr.Name)
		}
		if hdr.PAXRecords[ownedRecord] != "" {
			if err := copyOwnedEntry(ow, hdr, tr); err != nil {
				return false, err
			}
			hasOwned = true
			ownedNames = append(ownedNames, rel)
			switch hdr.Typeflag {
			case tar.TypeSymlink:
				ownedLinks = append(ownedLinks, rel)
			case tar.TypeLink:
				ownedNames = append(ownedNames, filepath.Clean(filepath.FromSlash(hdr.Linkname)))
			}
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(rel, 0o750); err != nil {
				return false, err
			}
		case tar.TypeReg:
			if err := extractFile(root, rel, hdr, tr); err != nil {
				return false, err
			}
		case tar.TypeSymlink:
			// Archives made before v0.64 wrote every link with an empty
			// target, so there is nothing to give back for those.
			if hdr.Linkname != "" {
				links = append(links, hdr)
			}
		default:
			// ArchiveProject writes no hard links outside owned paths, and
			// a pipe or device holds no data; neither is created.
		}
	}
	if err := ow.Close(); err != nil {
		return false, err
	}
	// A link under another link of the archive would be made through it,
	// and two links of one name would leave the last; neither comes from
	// ArchiveProject, so either means the archive is not ours.
	names := map[string]bool{}
	for _, hdr := range links {
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if names[rel] {
			return false, fmt.Errorf("archive has two links at %q", hdr.Name)
		}
		names[rel] = true
	}
	for _, rel := range ownedLinks {
		if names[rel] {
			return false, fmt.Errorf("archive has two links at %q", filepath.ToSlash(rel))
		}
		names[rel] = true
	}
	under := func(rel string) string {
		for up := filepath.Dir(rel); up != "."; up = filepath.Dir(up) {
			if names[up] {
				return up
			}
		}
		return ""
	}
	for _, hdr := range links {
		if up := under(filepath.Clean(filepath.FromSlash(hdr.Name))); up != "" {
			return false, fmt.Errorf("archive has link %q inside link %q", hdr.Name, filepath.ToSlash(up))
		}
	}
	for _, rel := range ownedNames {
		if up := under(rel); up != "" {
			return false, fmt.Errorf("archive has %q inside link %q", filepath.ToSlash(rel), filepath.ToSlash(up))
		}
	}
	for _, hdr := range links {
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if err := root.MkdirAll(filepath.Dir(rel), 0o750); err != nil {
			return false, err
		}
		if err := root.Symlink(hdr.Linkname, rel); err != nil {
			return false, err
		}
	}
	return hasOwned, nil
}

// copyOwnedEntry writes one owned entry to ow as it was archived. Only the
// kinds copyOwned writes are accepted, and a hard link must point at an
// earlier owned entry, which Docker then resolves inside the restore.
func copyOwnedEntry(ow *tar.Writer, hdr *tar.Header, r io.Reader) error {
	switch hdr.Typeflag {
	case tar.TypeDir, tar.TypeReg, tar.TypeSymlink, tar.TypeLink:
	default:
		return fmt.Errorf("archive has an owned entry of an unexpected kind at %q", hdr.Name)
	}
	if hdr.Typeflag == tar.TypeLink {
		target := path.Clean(hdr.Linkname)
		if path.IsAbs(target) || target == ".." || strings.HasPrefix(target, "../") {
			return fmt.Errorf("archive has a hard link %q to %q", hdr.Name, hdr.Linkname)
		}
	}
	out := &tar.Header{
		Typeflag: hdr.Typeflag, Name: hdr.Name, Linkname: hdr.Linkname, Size: hdr.Size,
		// Docker writes these as root, so no setuid or setgid bit comes
		// back: a database directory never needs one, and a tampered
		// archive could otherwise plant a root program on the host.
		Mode: hdr.Mode & 0o1777, Uid: hdr.Uid, Gid: hdr.Gid, ModTime: hdr.ModTime, Format: tar.FormatPAX,
	}
	if hdr.Typeflag != tar.TypeReg {
		out.Size = 0
	}
	if err := ow.WriteHeader(out); err != nil {
		return err
	}
	if out.Size > 0 {
		if _, err := io.CopyN(ow, r, out.Size); err != nil {
			return fmt.Errorf("restore %s: %w", hdr.Name, err)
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
	w, err := root.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, fs.FileMode(hdr.Mode&0o777))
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
func (f fsLocal) swapDir(ctx context.Context, staging, dir string) error {
	if err := f.checkRemovable(ctx, dir); err != nil {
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
		if err := f.removeTree(context.WithoutCancel(ctx), filepath.Dir(dir), hold); err != nil {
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
// holds files neither this process nor Docker can delete. Moving such a
// directory aside would let the next deploy start a database on an empty
// directory. A mount is refused outright: deleting through it would empty
// its source, outside the project. A directory this user cannot write, or
// another user's file in a sticky directory, such as a database directory a
// container owns, is deleted through the Docker file helper, so it is
// refused only when the helper cannot run. An immutable file still gets
// past it, to ErrRestoreLeftover.
func (f fsLocal) checkRemovable(ctx context.Context, dir string) error {
	mounts, stuck, err := removalBlockers(ctx, dir)
	if err != nil {
		return err
	}
	if len(mounts) > 0 {
		if mounts[0] == "." {
			return errors.New("stopped before changing anything: the project directory is a mount, which Windlass cannot replace")
		}
		return fmt.Errorf("stopped before changing anything: %s in the project is a mount, which Windlass will not delete through", strings.Join(mounts, ", "))
	}
	if len(stuck) == 0 {
		return nil
	}
	if err := f.l.helperUsable(ctx); err != nil {
		return fmt.Errorf("stopped before changing anything: Windlass cannot delete %s in the project, which a container may own, and %w", strings.Join(stuck, ", "), err)
	}
	return nil
}

// removalBlockers lists, up to three of each, the mounts at or under dir
// ("." for dir itself) and the paths this process cannot delete.
func removalBlockers(ctx context.Context, dir string) (mounted, stuck []string, err error) {
	var top unix.Stat_t
	if err := unix.Lstat(dir, &top); err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	mounts, err := mountsUnder(dir)
	if err != nil {
		return nil, nil, err
	}
	if mounts["."] {
		return []string{"."}, nil, nil
	}
	euid := uint32(os.Geteuid()) // #nosec G115 -- a uid fits in 32 bits
	full := func() error {
		if len(stuck) >= 3 && len(mounted) >= 3 {
			return filepath.SkipAll
		}
		return nil
	}
	note := func(path string) error {
		rel, _ := filepath.Rel(dir, path)
		if len(stuck) < 3 {
			stuck = append(stuck, rel)
		}
		return full()
	}
	noteMount := func(path string) error {
		rel, _ := filepath.Rel(dir, path)
		if len(mounted) < 3 {
			mounted = append(mounted, rel)
		}
		return full()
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
			if e := noteMount(path); e != nil {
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
		return nil, nil, err
	}
	return mounted, stuck, nil
}
