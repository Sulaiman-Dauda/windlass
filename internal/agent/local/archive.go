package local

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/windlass-dev/windlass/internal/agent"

	"filippo.io/age"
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

func (f fsLocal) OpenArchive(ctx context.Context, archivePath string) (io.ReadCloser, error) {
	clean, err := f.inBackupsDir(archivePath)
	if err != nil {
		return nil, err
	}
	return os.Open(clean) // #nosec G304 -- inside the backups dir
}

func (f fsLocal) ArchiveSHA256(ctx context.Context, archivePath string) (string, error) {
	r, err := f.OpenArchive(ctx, archivePath)
	if err != nil {
		return "", err
	}
	defer r.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, ctxReader{ctx, r}); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// spoolPrefix starts every SpoolFile name.
const spoolPrefix = ".windlass-spool-"

// leftoverAge is how old a .windlass- temp file in the backups dir must be
// before it counts as a crash's orphan. A spool is in use from the start of
// its dump to the end of its archive; six hours is far beyond both.
const leftoverAge = 6 * time.Hour

// removeLeftovers deletes temp files a crash left in the backups dir: a
// spooled dump, a decrypted archive, a half-written archive, a restore's
// copies or its download from S3. Most are plain copies of a project's data.
//
// At startup they all go, whatever their age: none outlives the process that
// made it, and the data dir's lock keeps a second panel out. The lock does not
// cover projects kept elsewhere (WINDLASS_PROJECTS): two panels whose projects
// dirs share a parent share its backups dir, and one starting fails the other's
// running backup or restore. Neither loses a finished backup. Before a
// spool the ones under leftoverAge are spared, since they may belong to
// another project's backup or restore running now.
func (l *Local) removeLeftovers(startup bool) {
	dir := l.backupsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), ".windlass-") {
			continue
		}
		info, err := e.Info()
		if err != nil || !startup && time.Since(info.ModTime()) <= leftoverAge {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if err := os.Remove(path); err != nil {
			slog.Warn("could not remove a file an interrupted backup or restore left", "path", path, "error", err)
			continue
		}
		slog.Info("removed a file an interrupted backup or restore left", "path", path, "size", info.Size())
	}
}

// SpoolFile writes r to a private temp file in the backups dir. The name
// starts with .windlass-spool- so a file left by a crash is plainly ours.
func (f fsLocal) SpoolFile(ctx context.Context, r io.Reader) (string, int64, error) {
	backups := f.l.backupsDir()
	if err := os.MkdirAll(backups, 0o700); err != nil {
		return "", 0, err
	}
	f.l.removeLeftovers(false)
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
// and a manifest, and 3 those that may also hold named volumes. Archives
// without a manifest are version 1.
const manifestVersion = 3

// ownedRecord is the PAX record on every entry copied through Docker, so a
// restore knows to give it back with its owner.
const ownedRecord = "WINDLASS.owned"

type archiveManifest struct {
	Version int                 `json:"version"`
	Owned   []string            `json:"owned,omitempty"`
	Skipped []agent.SkippedPath `json:"skipped,omitempty"`
	Volumes []archivedVolume    `json:"volumes,omitempty"`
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
	dropNested(skip)
	recipients, err := parseRecipients(req.Recipients)
	if err != nil {
		return agent.ArchiveInfo{}, err
	}
	ext := ".tar.gz"
	if len(recipients) > 0 {
		ext += ".age"
	}

	backups := f.l.backupsDir()
	if err := os.MkdirAll(backups, 0o700); err != nil {
		return agent.ArchiveInfo{}, err
	}
	nonce := make([]byte, 6)
	if _, err := rand.Read(nonce); err != nil {
		return agent.ArchiveInfo{}, fmt.Errorf("backup filename: %w", err)
	}
	name := fmt.Sprintf("%s-%s-%s%s", project, time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(nonce), ext)
	dest := filepath.Join(backups, name)

	out, err := os.CreateTemp(backups, ".windlass-*")
	if err != nil {
		return agent.ArchiveInfo{}, err
	}
	tmpName := out.Name()
	defer os.Remove(tmpName)

	// The hash is of the file as written, so of the ciphertext when the
	// archive is encrypted.
	sum := sha256.New()
	sink := io.MultiWriter(out, sum)
	var enc io.WriteCloser
	if len(recipients) > 0 {
		if enc, err = age.Encrypt(sink, recipients...); err != nil {
			_ = out.Close()
			return agent.ArchiveInfo{}, fmt.Errorf("encrypt the archive: %w", err)
		}
		sink = enc
	}
	gz := gzip.NewWriter(sink)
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
	// One Docker file helper serves the whole backup, started the first
	// time a path needs it.
	var helper *fileHelper
	var helperErr error
	getHelper := func() (*fileHelper, error) {
		if helper == nil && helperErr == nil {
			helper, helperErr = f.l.newFileHelper(ctx, dir, true, nil)
		}
		return helper, helperErr
	}
	defer func() {
		if helper != nil {
			helper.close()
		}
	}()
	euid := uint32(os.Geteuid()) // #nosec G115 -- a uid fits in 32 bits
	// foreign reports a directory or file another user owns, such as one a
	// container wrote. It is copied through Docker, which keeps its owner;
	// archived here it would come back owned by this user. When the helper
	// cannot run it is archived here as before.
	foreign := func(fi os.FileInfo) bool {
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid == euid || (!fi.IsDir() && !fi.Mode().IsRegular()) {
			return false
		}
		_, err := getHelper()
		return err == nil
	}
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
			if slash == agent.BackupStagingDir || slash == agent.VolumesArchiveDir || fi.Name() == ".git" {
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
		// .windlass/volumes is where the archive keeps named volumes. A
		// project file there would read back as a volume's.
		if slash == agent.VolumesArchiveDir || strings.HasPrefix(slash, agent.VolumesArchiveDir+"/") {
			return skipEntry(fi)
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
		if foreign(fi) {
			unreadable = append(unreadable, slash)
			return skipEntry(fi)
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
		info.Owned, owned, walkErr = archiveOwned(ctx, tw, getHelper, unreadable, skip)
		info.Skipped = append(info.Skipped, owned...)
	}
	if walkErr == nil {
		for name, src := range req.ExtraFiles {
			if walkErr = f.addExtra(tw, name, src); walkErr != nil {
				break
			}
		}
	}
	var volumes []archivedVolume
	if walkErr == nil && len(req.Volumes) > 0 {
		volumes, info.Volumes, walkErr = f.archiveVolumes(ctx, tw, req.Volumes)
	}
	if walkErr == nil {
		walkErr = writeManifest(tw, archiveManifest{
			Version: manifestVersion, Owned: info.Owned, Skipped: info.Skipped, Volumes: volumes,
		})
	}

	if err := tw.Close(); err != nil && walkErr == nil {
		walkErr = err
	}
	if err := gz.Close(); err != nil && walkErr == nil {
		walkErr = err
	}
	// Close writes age's last chunk, which marks the end of the file.
	if enc != nil {
		if err := enc.Close(); err != nil && walkErr == nil {
			walkErr = err
		}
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
	info.Path, info.Size, info.SHA256 = dest, st.Size(), hex.EncodeToString(sum.Sum(nil))
	return info, nil
}

// skipEntry is the walk's answer for a path it leaves out.
func skipEntry(fi os.FileInfo) error {
	if fi.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

// archiveOwned copies the paths this user cannot read, or does not own, into
// tw through the Docker file helper, keeping their owners and modes. When the helper cannot
// run, each path is returned as skipped, with why, rather than failing the
// whole backup.
//
// A path to skip inside one of them, such as a database's data under a
// directory its container owns, is left out of the copy and returned as
// skipped.
func archiveOwned(ctx context.Context, tw *tar.Writer, getHelper func() (*fileHelper, error), rels []string, skip map[string]string) ([]string, []agent.SkippedPath, error) {
	h, err := getHelper()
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
	var skipped []agent.SkippedPath
	leaveOut := func(name string) bool {
		for p, reason := range skip {
			if !atOrUnder(name, p) {
				continue
			}
			if !slices.ContainsFunc(skipped, func(s agent.SkippedPath) bool { return s.Path == p }) {
				skipped = append(skipped, agent.SkippedPath{Path: p, Kind: agent.SkipRequested, Reason: reason})
			}
			return true
		}
		return false
	}
	for _, rel := range rels {
		ls, err := copyOwned(ctx, h, tw, rel, leaveOut)
		if err != nil {
			return nil, nil, err
		}
		skipped = append(skipped, ls...)
	}
	slices.SortFunc(skipped, func(a, b agent.SkippedPath) int { return strings.Compare(a.Path, b.Path) })
	return rels, skipped, nil
}

// copyOwned appends the tree at rel, read through h, to tw under rel.
//
// Entries leaveOut names are not written. A hard link to one of them would
// have nothing to link to on restore, so it is left out too, and returned.
func copyOwned(ctx context.Context, h *fileHelper, tw *tar.Writer, rel string, leaveOut func(string) bool) ([]agent.SkippedPath, error) {
	rc, err := h.copyOut(ctx, rel)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	var links []agent.SkippedPath
	parent := path.Dir(rel)
	tr := tar.NewReader(ctxReader{ctx, rc})
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			if err := drainClean(rc); err != nil {
				return nil, fmt.Errorf("copy %s through Docker: %w", rel, err)
			}
			return links, nil
		}
		if err != nil {
			return nil, fmt.Errorf("copy %s through Docker: %w", rel, err)
		}
		name := path.Join(parent, path.Clean(hdr.Name))
		if name != rel && !strings.HasPrefix(name, rel+"/") {
			return nil, fmt.Errorf("copy %s through Docker: unexpected entry %q", rel, hdr.Name)
		}
		if leaveOut(name) {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
		case tar.TypeLink:
			hdr.Linkname = path.Join(parent, path.Clean(hdr.Linkname))
			if leaveOut(hdr.Linkname) {
				links = append(links, agent.SkippedPath{Path: name, Kind: agent.SkipRequested,
					Reason: "a hard link to " + hdr.Linkname + ", which this backup leaves out"})
				continue
			}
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
			return nil, err
		}
		if out.Size > 0 {
			if _, err := io.CopyN(tw, tr, out.Size); err != nil {
				return nil, fmt.Errorf("copy %s through Docker: %w", name, err)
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

func (f fsLocal) RestoreProject(ctx context.Context, project, archivePath string, volumes []string) error {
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
	if err := noCarryLeft(dir); err != nil {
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
	// The volumes asked for are spooled as one tar; the rest are read past.
	vols, err := os.CreateTemp(backups, ".windlass-volumes-*")
	if err != nil {
		_ = owned.Close()
		return err
	}
	defer os.Remove(vols.Name())
	want := map[string]bool{}
	for _, key := range volumes {
		want[key] = true
	}
	ex, err := extractArchive(ctx, clean, staging, owned, volumeSpool{vols, want})
	for _, c := range []*os.File{owned, vols} {
		if cerr := c.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		return err
	}
	m, err := readManifest(staging)
	if err != nil {
		return err
	}
	putBack, err := planVolumes(m, volumes)
	if err != nil {
		return err
	}
	if err := f.l.checkVolumesFree(ctx, project, putBack); err != nil {
		return err
	}
	var ownedKinds map[string]byte
	if ex.hasOwned {
		if ownedKinds, err = tarKinds(owned.Name()); err != nil {
			return err
		}
	}
	// A path a container owns that the archive does not hold is kept, as a
	// path the backup left out is: deleting it would pull files from under
	// a running container, such as a database added since the backup.
	lacking, err := ownedNotInArchive(dir, staging, m.Skipped, ownedKinds)
	if err != nil {
		return err
	}
	// Every check runs before the first move, so a refusal changes nothing.
	keep, err := planCarry(dir, staging, append(slices.Clone(m.Skipped), lacking...), ownedKinds)
	if err != nil {
		return err
	}

	// From here a failure puts back what was carried out of the project.
	var carried []string
	modesSet := false
	fail := func(err error) error {
		if errors.Is(err, errStranded) {
			keepStaging = true
		}
		// A folder archived without write access would stop a carried path
		// moving back out.
		if modesSet {
			if werr := f.stagingWritable(staging, ex.dirs); werr != nil {
				err = fmt.Errorf("%w; make the restore's folders writable again: %w", err, werr)
			}
		}
		if uerr := f.uncarry(ctx, dir, staging, carried); uerr != nil {
			keepStaging = true
			return fmt.Errorf("%w; files kept from the project are still in %s: %w", err, staging, uerr)
		}
		return err
	}
	for _, rel := range keep {
		if err := f.shift(ctx, dir, staging, rel); err != nil {
			if errors.Is(err, errNothingToKeep) {
				continue
			}
			return fail(fmt.Errorf("keep %s from the project: %w", rel, err))
		}
		carried = append(carried, rel)
	}
	if ex.hasOwned {
		if err := f.restoreOwned(ctx, staging, owned.Name()); err != nil {
			return fail(err)
		}
	}
	// Volumes go last before the swap: undoing them is a move inside each
	// volume, and the swap is one rename.
	put, err := f.l.putVolumes(ctx, project, vols.Name(), putBack)
	if err != nil {
		return fail(err)
	}
	// Modes just before the swap, once nothing more is written into
	// staging. The project directory itself is not in the archive, so
	// staging takes its mode.
	modesSet = true
	if err := f.stagingModes(dir, staging, ex.dirs); err != nil {
		return fail(f.l.undoVolumes(ctx, put, err))
	}
	if err := f.swapDir(ctx, staging, dir); err != nil {
		if !errors.Is(err, agent.ErrRestoreLeftover) {
			return fail(f.l.undoVolumes(ctx, put, err))
		}
		// staging is the project now, carried paths included; only the
		// old files are left to delete.
		if derr := f.l.dropVolumeHolds(ctx, put); derr != nil {
			return fmt.Errorf("%w; volumes: %w", err, derr)
		}
		return err
	}
	if err := f.l.dropVolumeHolds(ctx, put); err != nil {
		return fmt.Errorf("%w: volumes: %w", agent.ErrRestoreLeftover, err)
	}
	return nil
}

// ownedNotInArchive lists the outermost directories of the live project at
// dir that another user owns, or this user cannot read, and that the archive
// extracted to staging does not hold: not as a file there, not as an owned
// entry at or under it, and not inside a path the archive left out. A held
// directory is looked inside, so a database added within one since the
// backup is found. Only directories are kept: that is what a database
// writes to, and a file a container wrote since the backup, such as one
// planted in uploads, goes with the restore as any other file does.
func ownedNotInArchive(dir, staging string, skipped []agent.SkippedPath, owned map[string]byte) ([]agent.SkippedPath, error) {
	euid := uint32(os.Geteuid()) // #nosec G115 -- a uid fits in 32 bits
	var out []agent.SkippedPath
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return err
		}
		slash := filepath.ToSlash(rel)
		if slices.ContainsFunc(skipped, func(s agent.SkippedPath) bool { return atOrUnder(slash, path.Clean(s.Path)) }) {
			return skipDirEntry(d)
		}
		// A file a running app deleted mid-walk is no obstacle.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		mine := err == nil
		if err != nil && (d == nil || !d.IsDir() || !errors.Is(err, fs.ErrPermission)) {
			return err
		}
		if mine {
			if !d.IsDir() && !d.Type().IsRegular() {
				return nil
			}
			fi, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			st, ok := fi.Sys().(*syscall.Stat_t)
			mine = !ok || st.Uid == euid
		}
		if mine {
			return nil
		}
		// A path the archive left out lies inside: it is kept on its own,
		// and two kept paths may not nest.
		if slices.ContainsFunc(skipped, func(s agent.SkippedPath) bool { return atOrUnder(path.Clean(s.Path), slash) }) {
			return nil
		}
		held := inStaging(staging, rel)
		for name := range owned {
			if atOrUnder(name, slash) {
				held = true
				break
			}
		}
		if held {
			// Looked inside when it can be read; one this user cannot list
			// comes back with err set, and stops there.
			if err == nil && d.IsDir() {
				return nil
			}
			return skipDirEntry(d)
		}
		if d.IsDir() {
			out = append(out, agent.SkippedPath{Path: slash, Kind: agent.SkipRequested,
				Reason: "a container owns it and the backup does not hold it"})
		}
		return skipDirEntry(d)
	})
	return out, err
}

// inStaging reports whether staging holds rel, with every folder on the way
// a real folder: a link on the way would be followed, perhaps out of
// staging, and say a path is held that is not.
func inStaging(staging, rel string) bool {
	p := staging
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, part := range parts {
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		if err != nil {
			return false
		}
		if i < len(parts)-1 && !fi.IsDir() {
			return false
		}
	}
	return true
}

func skipDirEntry(d fs.DirEntry) error {
	if d != nil && d.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

// stagingModes gives staging's directories their archived modes and
// staging itself the mode of the project directory it replaces.
func (f fsLocal) stagingModes(dir, staging string, dirs []dirMode) error {
	root, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := setDirModes(root, dirs); err != nil {
		return err
	}
	if fi, err := os.Stat(dir); err == nil {
		return os.Chmod(staging, fi.Mode().Perm())
	}
	return nil
}

// stagingWritable gives staging's archived folders owner access again, as
// they were made during the restore, so a failed one can move carried
// paths back. Shallowest first, so each folder can be reached.
func (f fsLocal) stagingWritable(staging string, dirs []dirMode) error {
	root, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer root.Close()
	if fi, err := os.Stat(staging); err == nil {
		if err := os.Chmod(staging, fi.Mode().Perm()|0o700); err != nil {
			return err
		}
	}
	sorted := slices.Clone(dirs)
	slices.SortFunc(sorted, func(a, b dirMode) int {
		return strings.Count(a.rel, string(filepath.Separator)) - strings.Count(b.rel, string(filepath.Separator))
	})
	for _, d := range sorted {
		if err := root.Chmod(d.rel, d.mode|0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// volumeSpool is where extractArchive writes the entries of the volumes a
// restore puts back.
type volumeSpool struct {
	w    io.Writer
	want map[string]bool
}

// dropNested deletes each path of skip that lies inside another. The outer
// one covers it, and the copy through Docker would otherwise record both
// in map order, which a restore refuses.
func dropNested(skip map[string]string) {
	for p := range skip {
		for q := range skip {
			if p != q && atOrUnder(p, q) {
				delete(skip, p)
				break
			}
		}
	}
}

// noCarryLeft refuses a restore while the project holds a holding dir an
// earlier restore left when it stopped part way: a path it was keeping may
// still be inside, and the restore would delete it with the old files.
func noCarryLeft(dir string) error {
	left, err := filepath.Glob(filepath.Join(dir, ".windlass-carry-*"))
	if err != nil || len(left) == 0 {
		return err
	}
	return fmt.Errorf("stopped before changing anything: %s was left by a restore that stopped part way and may hold project files; move what it holds back into the project, then delete it", left[0])
}

// restoreOwned copies the owned entries spooled at src into staging through
// the Docker file helper, which gives them back their owners and modes. The
// helper mounts staging alone. A kept database dir in staging may still be
// written by its container, but no owned entry reaches it: planCarry
// refused any at or under a kept path.
func (f fsLocal) restoreOwned(ctx context.Context, staging, src string) error {
	in, err := os.Open(src) // #nosec G304 -- src is a temp file this restore created in the backups dir
	if err != nil {
		return err
	}
	defer in.Close()
	h, err := f.l.newFileHelper(ctx, staging, false, nil)
	if err != nil {
		return fmt.Errorf("stopped before changing anything: the backup holds files a container owns, which only Docker can put back: %w", err)
	}
	defer h.close()
	return h.copyIn(ctx, ".", in)
}

// tarKinds maps the cleaned entry names of the tar at src, and its hard
// link targets, to their tar type.
func tarKinds(src string) (map[string]byte, error) {
	in, err := os.Open(src) // #nosec G304 -- src is a temp file this restore created in the backups dir
	if err != nil {
		return nil, err
	}
	defer in.Close()
	kinds := map[string]byte{}
	tr := tar.NewReader(in)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return kinds, nil
		}
		if err != nil {
			return nil, err
		}
		kinds[path.Clean(hdr.Name)] = hdr.Typeflag
		if hdr.Typeflag == tar.TypeLink {
			if _, seen := kinds[path.Clean(hdr.Linkname)]; !seen {
				kinds[path.Clean(hdr.Linkname)] = tar.TypeReg
			}
		}
	}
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

// atOrUnder reports whether the slash path p is base or inside it.
func atOrUnder(p, base string) bool {
	return p == base || strings.HasPrefix(p, base+"/")
}

// planCarry checks the paths a backup left out against the archive and the
// live project, and returns those to keep from the project, which a restore
// carries into staging. The archive's manifest names them, so none may be
// in the archive, nested in another, or reached through a link of the
// archive or of the project: each would put back or move the wrong files.
func planCarry(dir, staging string, skipped []agent.SkippedPath, owned map[string]byte) ([]string, error) {
	live, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer live.Close()
	stage, err := os.OpenRoot(staging)
	if err != nil {
		return nil, err
	}
	defer stage.Close()

	var rels, keep []string
	for _, s := range skipped {
		rel, err := cleanRel(s.Path)
		if err != nil {
			return nil, err
		}
		for _, other := range rels {
			if atOrUnder(rel, other) || atOrUnder(other, rel) {
				return nil, fmt.Errorf("archive manifest leaves out both %s and %s", other, rel)
			}
		}
		rels = append(rels, rel)
		// Docker replaces a directory with an entry of another kind, so an
		// owned entry on the way to rel must be a directory, or it would
		// delete what the restore keeps.
		for name, kind := range owned {
			if atOrUnder(name, rel) {
				return nil, fmt.Errorf("archive holds %s, which its manifest says it left out", name)
			}
			if atOrUnder(rel, name) && kind != tar.TypeDir {
				return nil, fmt.Errorf("archive has %s on the way to %s, which is not a directory", name, rel)
			}
		}
		if err := noLinkOnPath(stage, rel, true); err != nil {
			return nil, fmt.Errorf("archive: %w", err)
		}
		if err := noLinkOnPath(live, rel, false); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("project: %w", err)
		}
		keep = append(keep, rel)
	}
	return keep, nil
}

// noLinkOnPath checks each directory on the way to rel under root is a real
// directory. With absent, rel itself must not exist; otherwise it must, and
// fs.ErrNotExist says it does not. A directory this user cannot read ends
// the check: the Docker file helper that moves rel mounts root's directory
// alone, so a link below it resolves inside that directory.
func noLinkOnPath(root *os.Root, rel string, absent bool) error {
	parts := strings.Split(rel, "/")
	for i := range parts {
		sub := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(sub)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if absent {
				return nil
			}
			return err
		case errors.Is(err, fs.ErrPermission):
			return nil
		case err != nil:
			return err
		}
		if i == len(parts)-1 {
			if absent {
				return fmt.Errorf("%s exists, which the manifest says was left out", rel)
			}
			return nil
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s on the way to %s is not a directory", sub, rel)
		}
	}
	return nil
}

// uncarry moves carried paths back into the project after a failed restore.
func (f fsLocal) uncarry(ctx context.Context, dir, staging string, carried []string) error {
	var errs []error
	for _, rel := range carried {
		if err := f.shift(context.WithoutCancel(ctx), staging, dir, rel); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", rel, err))
		}
	}
	return errors.Join(errs...)
}

// swapFault, set only by tests, fails the swap before it moves anything.
var swapFault func() error

// shiftFault, set only by tests, fails a shift of the rel it names.
var shiftFault func(rel string) error

// errStranded marks a shift that failed and could not put rel back either:
// rel is in a holding dir the error names, which must not be deleted.
var errStranded = errors.New("files were left in a holding directory")

// errNothingToKeep marks a shift whose rel no longer exists in the project,
// which a check by this user could not see under a directory it cannot read.
var errNothingToKeep = errors.New("nothing to keep")

// shift moves rel from the directory from to the same place in to. Neither
// move reaches past its own directory: rel goes into a fresh holding dir
// inside from, the holding dir, which this user owns, is renamed into to,
// and rel is moved out of it there. So a link on rel's way, planted by a
// container or an archive, cannot carry anything into another project.
func (f fsLocal) shift(ctx context.Context, from, to, rel string) error {
	if shiftFault != nil {
		if err := shiftFault(rel); err != nil {
			return err
		}
	}
	hold, err := os.MkdirTemp(from, ".windlass-carry-*")
	if err != nil {
		return err
	}
	name := filepath.Base(hold)
	held := name + "/x"
	if err := f.moveWithin(ctx, from, rel, held); err != nil {
		_ = os.Remove(hold)
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %w", errNothingToKeep, err)
		}
		return err
	}
	back := func(err error) error {
		if uerr := f.moveWithin(context.WithoutCancel(ctx), from, held, rel); uerr != nil {
			return fmt.Errorf("%w; %w: %s is now at %s/x: %w", err, errStranded, rel, hold, uerr)
		}
		_ = os.Remove(hold)
		return err
	}
	if err := os.Rename(hold, filepath.Join(to, name)); err != nil {
		return back(err)
	}
	root, err := os.OpenRoot(to)
	if err == nil {
		err = root.MkdirAll(path.Dir(rel), 0o750)
		if err == nil {
			err = f.moveWithin(ctx, to, held, rel)
		}
		if err == nil {
			_ = root.Remove(name)
		}
		_ = root.Close()
	}
	if err != nil {
		if rerr := os.Rename(filepath.Join(to, name), hold); rerr != nil {
			return fmt.Errorf("%w; %w: %s is now at %s/x: %w", err, errStranded, rel, filepath.Join(to, name), rerr)
		}
		return back(err)
	}
	return nil
}

// moveWithin renames from to to, slash paths under dir, without leaving dir.
// It goes through the Docker file helper, mounted on dir alone, when this
// user may not: a directory another user owns cannot change parent without
// write access to it.
func (f fsLocal) moveWithin(ctx context.Context, dir, from, to string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	err = root.Rename(from, to)
	_ = root.Close()
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if herr := f.l.helperMove(ctx, dir, from, to); herr != nil {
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

// extracted is what extractArchive reports: whether the archive held owned
// entries, and the directories it made with their archived modes.
type extracted struct {
	hasOwned bool
	dirs     []dirMode
}

type dirMode struct {
	rel  string
	mode fs.FileMode
}

// setDirModes gives each directory its archived mode, deepest first, so a
// directory that loses its write bit has nothing left to take in. Setuid,
// setgid and sticky bits are not given back, as for files.
func setDirModes(root *os.Root, dirs []dirMode) error {
	sorted := slices.Clone(dirs)
	slices.SortFunc(sorted, func(a, b dirMode) int {
		return strings.Count(b.rel, string(filepath.Separator)) - strings.Count(a.rel, string(filepath.Separator))
	})
	for _, d := range sorted {
		if err := root.Chmod(d.rel, d.mode); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("restore the mode of %s: %w", filepath.ToSlash(d.rel), err)
		}
	}
	return nil
}

// extractArchive unpacks the archive at src into the empty dir dst. Every
// write goes through a root on dst and symlinks are made last, so no entry
// can be written through a link, wherever it points. Entries the archive
// copied through Docker are written as a tar to owned instead, for the
// caller to put back with their owners; it reports whether there were any.
// Entries of the volumes vols wants are written as a tar to vols.w, and
// those of other volumes are read past; none lands in dst.
//
// Directories are made writable for the restore; their archived modes are
// returned for setDirModes once nothing more is written into dst. The gzip
// stream is read to its end, so its checksum is checked: tar stops at its
// end blocks, and damaged bytes that still inflate would pass unseen.
func extractArchive(ctx context.Context, src, dst string, owned io.Writer, vols volumeSpool) (extracted, error) {
	in, err := os.Open(src) // #nosec G304 -- the caller checks src is in the backups dir
	if err != nil {
		return extracted{}, err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return extracted{}, err
	}
	defer gz.Close()
	root, err := os.OpenRoot(dst)
	if err != nil {
		return extracted{}, err
	}
	defer root.Close()

	ow := tar.NewWriter(owned)
	vw := tar.NewWriter(vols.w)
	var out extracted
	tr := tar.NewReader(ctxReader{ctx, gz})
	var links []*tar.Header
	// Docker writes owned entries as root and follows links on the way, so
	// none may sit under a link of the archive, owned or not.
	var ownedNames, ownedLinks []string
	for {
		if ctx.Err() != nil {
			return extracted{}, ctx.Err()
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			if _, err := io.Copy(io.Discard, ctxReader{ctx, gz}); err != nil {
				return extracted{}, fmt.Errorf("the archive is damaged: %w", err)
			}
			break
		}
		if err != nil {
			return extracted{}, err
		}
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if filepath.IsAbs(rel) || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return extracted{}, fmt.Errorf("archive contains invalid path %q", hdr.Name)
		}
		slash := filepath.ToSlash(rel)
		if key, ok := hdr.PAXRecords[volumeRecord]; ok {
			if !volumeKeyPattern.MatchString(key) || !atOrUnder(slash, volumePrefix(key)) {
				return extracted{}, fmt.Errorf("archive has volume entry %q outside volume %q", hdr.Name, key)
			}
			if vols.want[key] {
				if err := copyVolumeEntry(vw, hdr, tr); err != nil {
					return extracted{}, err
				}
			}
			continue
		}
		// Only volume entries may sit under .windlass/volumes; an archive
		// from before v0.64 has none there, and a project file there is
		// never put back.
		if atOrUnder(slash, agent.VolumesArchiveDir) {
			continue
		}
		if hdr.PAXRecords[ownedRecord] != "" {
			if err := copyOwnedEntry(ow, hdr, tr); err != nil {
				return extracted{}, err
			}
			out.hasOwned = true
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
				return extracted{}, err
			}
			out.dirs = append(out.dirs, dirMode{rel, fs.FileMode(hdr.Mode & 0o777)})
		case tar.TypeReg:
			if err := extractFile(root, rel, hdr, tr); err != nil {
				return extracted{}, err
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
		return extracted{}, err
	}
	if err := vw.Close(); err != nil {
		return extracted{}, err
	}
	// A link under another link of the archive would be made through it,
	// and two links of one name would leave the last; neither comes from
	// ArchiveProject, so either means the archive is not ours.
	names := map[string]bool{}
	for _, hdr := range links {
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if names[rel] {
			return extracted{}, fmt.Errorf("archive has two links at %q", hdr.Name)
		}
		names[rel] = true
	}
	for _, rel := range ownedLinks {
		if names[rel] {
			return extracted{}, fmt.Errorf("archive has two links at %q", filepath.ToSlash(rel))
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
			return extracted{}, fmt.Errorf("archive has link %q inside link %q", hdr.Name, filepath.ToSlash(up))
		}
	}
	for _, rel := range ownedNames {
		if up := under(rel); up != "" {
			return extracted{}, fmt.Errorf("archive has %q inside link %q", filepath.ToSlash(rel), filepath.ToSlash(up))
		}
	}
	for _, hdr := range links {
		rel := filepath.Clean(filepath.FromSlash(hdr.Name))
		if err := root.MkdirAll(filepath.Dir(rel), 0o750); err != nil {
			return extracted{}, err
		}
		if err := root.Symlink(hdr.Linkname, rel); err != nil {
			return extracted{}, err
		}
	}
	return out, nil
}

// copyVolumeEntry writes one volume entry to vw as it was archived. Only
// the kinds copyVolumeEntries writes are accepted; volumeEntries checks
// names and hard links when it reads them back.
func copyVolumeEntry(vw *tar.Writer, hdr *tar.Header, r io.Reader) error {
	switch hdr.Typeflag {
	case tar.TypeDir, tar.TypeReg, tar.TypeSymlink, tar.TypeLink:
	default:
		return fmt.Errorf("archive has volume entry %q of type %q", hdr.Name, hdr.Typeflag)
	}
	if hdr.Typeflag != tar.TypeReg && hdr.Size != 0 {
		return fmt.Errorf("archive has volume entry %q with data", hdr.Name)
	}
	if err := vw.WriteHeader(hdr); err != nil {
		return err
	}
	if hdr.Size > 0 {
		if _, err := io.CopyN(vw, r, hdr.Size); err != nil {
			return fmt.Errorf("read %s: %w", hdr.Name, err)
		}
	}
	return nil
}

// copyOwnedEntry writes one owned entry to ow as it was archived. Only the
// kinds copyOwned writes are accepted, and a hard link must stay inside the
// archive; Docker resolves it inside the helper's mount of staging.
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
	// OpenFile's mode passes through the umask, which under the service's
	// 0077 would make a 0644 file 0600.
	if err := w.Chmod(fs.FileMode(hdr.Mode & 0o777)); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

// swapDir puts staging in place of dir. The old dir is moved aside first and
// only deleted once staging is in place, so a failure part way leaves the
// project as it was rather than half deleted.
func (f fsLocal) swapDir(ctx context.Context, staging, dir string) error {
	if swapFault != nil {
		if err := swapFault(); err != nil {
			return err
		}
	}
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
	// The old project is deleted through a helper on its parent, so that is
	// the helper tried here, the same-directory check included.
	h, err := f.l.newFileHelper(ctx, filepath.Dir(dir), true, nil)
	if err != nil {
		return fmt.Errorf("stopped before changing anything: Windlass cannot delete %s in the project, which a container may own, and %w", strings.Join(stuck, ", "), err)
	}
	h.close()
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
