package local

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/windlass-dev/windlass/internal/agent"
)

// A backup copies each named volume through a helper container that mounts
// it, read-only, at helperMount, and writes its entries into the archive
// under agent.VolumesArchiveDir/<key>, each marked with volumeRecord. A
// restore copies them back through a helper that mounts the volume
// read-write. The files never pass through the host's own filesystem, so
// owners, modes and hard links come back as Docker read them.

// volumeRecord is the PAX record on every volume entry of an archive. Its
// value is the volume's key, which must match the entry's directory.
const volumeRecord = "WINDLASS.volume"

// volumeKeyPattern is a compose volume key, and volumeNamePattern a Docker
// volume name. Neither can hold a slash or start with a dot.
var (
	volumeKeyPattern  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	volumeNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)
)

// archivedVolume is a volume as the archive's manifest records it: enough to
// create it again with the name, driver and labels Compose gave it.
type archivedVolume struct {
	Key        string            `json:"key"`
	Name       string            `json:"name"`
	Driver     string            `json:"driver,omitempty"`
	DriverOpts map[string]string `json:"driver_opts,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	// Status is agent.VolumeIncluded or agent.VolumeFailed. A failed
	// volume's entries are in the archive up to where the copy stopped,
	// and are never restored.
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	Size   int64  `json:"size"`
}

// volumePrefix is the archive directory of the volume key.
func volumePrefix(key string) string { return agent.VolumesArchiveDir + "/" + key }

// newVolumeHelper creates a helper with the Docker volume name mounted at
// helperMount. The volume must exist: mounting one that does not creates it.
// NoCopy keeps Docker from filling an empty volume from the image.
func (l *Local) newVolumeHelper(ctx context.Context, name string, readOnly bool, cmd []string) (*fileHelper, error) {
	cli, err := l.helperReady(ctx)
	if err != nil {
		return nil, err
	}
	id, err := createHelper(ctx, cli, mount.Mount{
		Type: mount.TypeVolume, Source: name, Target: helperMount, ReadOnly: readOnly,
		VolumeOptions: &mount.VolumeOptions{NoCopy: true},
	}, cmd)
	if err != nil {
		return nil, err
	}
	return &fileHelper{cli: cli, id: id, cmd: cmd}, nil
}

// volumeRun runs one busybox command in a helper over the volume name.
func (l *Local) volumeRun(ctx context.Context, name string, args ...string) error {
	h, err := l.newVolumeHelper(ctx, name, false, args)
	if err != nil {
		return err
	}
	defer h.close()
	return h.run(ctx)
}

// archiveVolumes copies each volume of vols into tw. A volume that cannot be
// copied whole is recorded as failed, with why, and the backup goes on: one
// busy volume must not cost the project its other data. Only an error
// writing tw, or the backup's end, is returned.
func (f fsLocal) archiveVolumes(ctx context.Context, tw *tar.Writer, vols []agent.ArchiveVolume) ([]archivedVolume, []agent.VolumeResult, error) {
	var archived []archivedVolume
	var results []agent.VolumeResult
	seen := map[string]bool{}
	for _, v := range vols {
		if !volumeKeyPattern.MatchString(v.Key) || !volumeNamePattern.MatchString(v.Name) {
			return nil, nil, fmt.Errorf("invalid volume %q (%q)", v.Key, v.Name)
		}
		if seen[v.Key] {
			return nil, nil, fmt.Errorf("volume %q named twice", v.Key)
		}
		seen[v.Key] = true
		a, res, err := f.archiveVolume(ctx, tw, v)
		if err != nil {
			return nil, nil, err
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if a != nil {
			archived = append(archived, *a)
		}
		results = append(results, res)
	}
	return archived, results, nil
}

// archiveVolume copies one volume into tw. It returns the manifest record,
// nil when nothing was written, and the result for the backup's row.
func (f fsLocal) archiveVolume(ctx context.Context, tw *tar.Writer, v agent.ArchiveVolume) (*archivedVolume, agent.VolumeResult, error) {
	res := agent.VolumeResult{Key: v.Key, Name: v.Name}
	fail := func(reason string) agent.VolumeResult {
		res.Status, res.Reason = agent.VolumeFailed, reason
		return res
	}
	cli, err := f.l.helperReady(ctx)
	if err != nil {
		return nil, fail("Windlass could not copy it through Docker: " + err.Error()), nil
	}
	insp, err := cli.VolumeInspect(ctx, v.Name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		res.Status, res.Reason = agent.VolumeSkipped, "Docker has no volume "+v.Name+" yet"
		return nil, res, nil
	}
	if err != nil {
		return nil, fail("Docker could not read the volume: " + err.Error()), nil
	}
	h, err := f.l.newVolumeHelper(ctx, v.Name, true, nil)
	if err != nil {
		return nil, fail("Windlass could not copy it through Docker: " + err.Error()), nil
	}
	defer h.close()
	rc, err := h.copyOut(ctx, ".")
	if err != nil {
		return nil, fail(err.Error()), nil
	}
	defer rc.Close()

	a := &archivedVolume{
		Key: v.Key, Name: v.Name, Driver: insp.Volume.Driver,
		DriverOpts: insp.Volume.Options, Labels: insp.Volume.Labels,
		Status: agent.VolumeIncluded,
	}
	size, reason, err := copyVolumeEntries(ctx, tw, rc, v.Key)
	if err != nil {
		return nil, res, err
	}
	a.Size, res.Size = size, size
	if reason != "" {
		a.Status, a.Reason = agent.VolumeFailed, reason
		return a, fail(reason), nil
	}
	res.Status = agent.VolumeIncluded
	return a, res, nil
}

// copyVolumeEntries writes the tar Docker streams from a volume helper into
// tw under the key's archive directory and returns the bytes of file data.
// A reason is returned when the stream broke, such as a file that grew or
// shrank while it was read: the file in hand is padded to its recorded size
// so the archive stays readable. An error is returned only for tw.
func copyVolumeEntries(ctx context.Context, tw *tar.Writer, rc io.Reader, key string) (int64, string, error) {
	base := path.Base(helperMount)
	prefix := volumePrefix(key)
	// Docker names entries after the mount, windlass-host/...; Podman's
	// Docker API names a mount's own entries from its root, /... .
	rename := func(name string) (string, bool) {
		clean := path.Clean(name)
		if clean == base || clean == "/" {
			return prefix, true
		}
		for _, root := range []string{base + "/", "/"} {
			if rest, ok := strings.CutPrefix(clean, root); ok {
				return prefix + "/" + rest, true
			}
		}
		return "", false
	}
	var size int64
	tr := tar.NewReader(ctxReader{ctx, rc})
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return size, "the copy through Docker stopped: " + err.Error(), nil
		}
		name, ok := rename(hdr.Name)
		if !ok {
			return size, fmt.Sprintf("the copy through Docker held an unexpected entry %q", hdr.Name), nil
		}
		link := hdr.Linkname
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
		case tar.TypeLink:
			if link, ok = rename(hdr.Linkname); !ok {
				return size, fmt.Sprintf("the copy through Docker held a hard link to %q", hdr.Linkname), nil
			}
		default:
			// A socket, pipe or device holds no data to give back.
			continue
		}
		out := &tar.Header{
			Typeflag: hdr.Typeflag, Name: name, Linkname: link,
			Size: hdr.Size, Mode: hdr.Mode, Uid: hdr.Uid, Gid: hdr.Gid,
			ModTime:    hdr.ModTime,
			PAXRecords: map[string]string{volumeRecord: key},
			Format:     tar.FormatPAX,
		}
		if hdr.Typeflag != tar.TypeReg {
			out.Size = 0
		}
		if err := tw.WriteHeader(out); err != nil {
			return size, "", err
		}
		if out.Size == 0 {
			continue
		}
		n, readErr, writeErr := copyData(tw, tr, out.Size)
		if writeErr != nil {
			return size, "", writeErr
		}
		size += n
		if readErr != nil {
			if _, err := io.CopyN(tw, zeros{}, out.Size-n); err != nil {
				return size, "", err
			}
			return size, fmt.Sprintf("the copy through Docker stopped at %s: %v; a file may have changed while it was read",
				strings.TrimPrefix(name, prefix+"/"), readErr), nil
		}
	}
	if err := drainClean(rc); err != nil {
		return size, "the copy through Docker did not end cleanly: " + err.Error(), nil
	}
	return size, "", nil
}

// copyData copies n bytes from r to w and says which side failed.
func copyData(w io.Writer, r io.Reader, n int64) (copied int64, readErr, writeErr error) {
	buf := make([]byte, 64*1024)
	for copied < n {
		chunk := buf[:min(int64(len(buf)), n-copied)]
		k, err := io.ReadFull(r, chunk)
		if k > 0 {
			if _, werr := w.Write(chunk[:k]); werr != nil {
				return copied, nil, werr
			}
			copied += int64(k)
		}
		if err != nil {
			return copied, err, nil
		}
	}
	return copied, nil, nil
}

// zeros reads as an endless run of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// drainClean reads what follows a tar's end. Only zero padding may: when
// Docker fails after it has sent its headers, it appends the error's text to
// a body that otherwise ends cleanly, and a stream cut at an entry boundary
// reads as a whole tar.
func drainClean(r io.Reader) error {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if i := bytes.IndexFunc(buf[:n], func(c rune) bool { return c != 0 }); i >= 0 {
			end := min(n, i+200)
			return fmt.Errorf("unexpected data after the archive: %q", buf[i:end])
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// planVolumes returns the manifest's records for keys, refusing any key the
// archive does not hold whole.
func planVolumes(m archiveManifest, keys []string) ([]archivedVolume, error) {
	var out []archivedVolume
	for _, key := range keys {
		if slices.ContainsFunc(out, func(v archivedVolume) bool { return v.Key == key }) {
			return nil, fmt.Errorf("volume %s named twice", key)
		}
		i := slices.IndexFunc(m.Volumes, func(v archivedVolume) bool { return v.Key == key })
		if i < 0 {
			return nil, fmt.Errorf("stopped before changing anything: this backup does not hold volume %s", key)
		}
		v := m.Volumes[i]
		if v.Status != agent.VolumeIncluded {
			return nil, fmt.Errorf("stopped before changing anything: this backup's copy of volume %s is incomplete (%s)", key, v.Reason)
		}
		if !volumeNamePattern.MatchString(v.Name) {
			return nil, fmt.Errorf("archive manifest names volume %s as %q", key, v.Name)
		}
		out = append(out, v)
	}
	return out, nil
}

// checkVolumesFree refuses volumes that another project's containers or
// labels claim, or that a running container mounts, and a Docker disk
// without room for them. A volume's old
// contents stay in it until the restore is in place, so the room needed is
// the restored size on top of what is there.
func (l *Local) checkVolumesFree(ctx context.Context, project string, vols []archivedVolume) error {
	if len(vols) == 0 {
		return nil
	}
	cli, err := l.helperReady(ctx)
	if err != nil {
		return fmt.Errorf("stopped before changing anything: volumes are put back through Docker, and %w", err)
	}
	var need int64
	for _, v := range vols {
		need += v.Size
		if err := volumeClaimed(ctx, cli, v, project); err != nil {
			return fmt.Errorf("stopped before changing anything: %w", err)
		}
		if err := volumeUsers(ctx, cli, v.Name, project); err != nil {
			return fmt.Errorf("stopped before changing anything: %w", err)
		}
		if err := l.checkLeftover(ctx, cli, v.Name); err != nil {
			return fmt.Errorf("stopped before changing anything: %w", err)
		}
	}
	free, err := dockerLocal{l}.FreeSpace(ctx)
	if err != nil {
		return fmt.Errorf("check Docker's free space: %w", err)
	}
	if uint64(need) > free { // #nosec G115 -- need is a sum of non-negative sizes
		return fmt.Errorf("stopped before changing anything: the volumes need %s and Docker's disk has %s free", humanBytes(uint64(need)), humanBytes(free)) // #nosec G115 -- need is a sum of non-negative sizes
	}
	return nil
}

// volumeClaimed refuses a volume whose compose label, in the archive or on
// the volume Docker has, names a project other than project: the restore
// would replace another project's data.
func volumeClaimed(ctx context.Context, cli *client.Client, v archivedVolume, project string) error {
	if p := v.Labels[labelComposeProject]; p != "" && p != project {
		return fmt.Errorf("the backup's volume %s belongs to project %s, not %s", v.Name, p, project)
	}
	insp, err := cli.VolumeInspect(ctx, v.Name, client.VolumeInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect volume %s: %w", v.Name, err)
	}
	if p := insp.Volume.Labels[labelComposeProject]; p != "" && p != project {
		return fmt.Errorf("volume %s belongs to project %s, not %s", v.Name, p, project)
	}
	return nil
}

// volumeUsers refuses a volume that a running container mounts, in any
// project, or that a stopped container outside project mounts: that
// container would start again on data that is not its own. Windlass's own
// helpers are left to their cleanup.
func volumeUsers(ctx context.Context, cli *client.Client, name, project string) error {
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All: true, Filters: make(client.Filters).Add("volume", name),
	})
	if err != nil {
		return fmt.Errorf("list the containers using volume %s: %w", name, err)
	}
	for _, c := range list.Items {
		id := c.ID
		if len(c.Names) > 0 {
			id = strings.TrimPrefix(c.Names[0], "/")
		}
		switch c.State {
		case "exited", "created", "dead":
			if c.Labels[labelComposeProject] == project || c.Labels["windlass.helper"] != "" {
				continue
			}
			return fmt.Errorf("stopped container %s, which is not in project %s, uses volume %s; remove it, then restore again",
				id, project, name)
		}
		return fmt.Errorf("container %s (%s) uses volume %s; stop the services that use it, then restore again",
			id, c.State, name)
	}
	return nil
}

// checkLeftover refuses a volume that still holds the old contents of a
// restore that did not finish: they may be the only copy of that data, and
// a new restore would delete them. A volume Docker does not have passes,
// and is not created by the check.
func (l *Local) checkLeftover(ctx context.Context, cli *client.Client, name string) error {
	if _, err := cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); cerrdefs.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	err := l.volumeRun(ctx, name, "sh", "-c", volumeLeftover)
	var code exitStatus
	if errors.As(err, &code) && code == 4 {
		return fmt.Errorf("volume %s holds a %s* directory: its contents from before an earlier restore, which that restore did not finish or could not delete. It may be the only copy of that data; move or delete it, then restore again",
			name, volumeHoldPrefix)
	}
	if err != nil {
		return fmt.Errorf("look for a leftover restore in volume %s: %w", name, err)
	}
	return nil
}

// humanBytes formats n bytes for a message.
func humanBytes(n uint64) string {
	units := [...]string{"B", "KiB", "MiB", "GiB", "TiB"}
	v, i := float64(n), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	switch {
	case i == 0:
		return fmt.Sprintf("%d B", n)
	case v >= 100:
		// toFixed rounds a half up and %f to even, so round first.
		return fmt.Sprintf("%.0f %s", math.Round(v), units[i])
	default:
		return fmt.Sprintf("%.1f %s", math.Round(v*10)/10, units[i])
	}
}

// putVolume is one volume a restore has changed, and how to undo it.
type putVolume struct {
	v archivedVolume
	// created is set when the restore made the volume, so undo removes it.
	created bool
	// hold names the directory inside the volume that keeps its old
	// contents until the restore is in place.
	hold string
	// copying is set once the copy in begins, so undo may delete what is
	// outside hold.
	copying bool
}

// The scripts below run in a helper over the volume, with the hold name as
// $1. aside moves the volume's contents into $1 and records its top
// directory's owner and mode in $1.root. back undoes a restore whose copy
// had begun: it deletes what the copy wrote and moves the old contents
// back. unaside undoes an aside that stopped part way, before any copy, so
// it deletes nothing: what was not moved is still the old contents. drop
// deletes the old contents once the restore is in place.
const (
	volumeEach = `for f in * .[!.]* ..?*; do { [ -e "$f" ] || [ -L "$f" ]; } || continue; ` +
		`case "$f" in "$1"|"$1.root") continue;; esac; `
	volumeReturn = `for f in "$1"/* "$1"/.[!.]* "$1"/..?*; do { [ -e "$f" ] || [ -L "$f" ]; } || continue; mv -- "$f" .; done; rmdir "$1"; `
	volumeAside  = `set -e; cd ` + helperMount + `; if [ -e "$1" ] || [ -e "$1.root" ]; then exit 3; fi; ` +
		`mkdir "$1"; stat -c '%u %g %a' . > "$1.root"; ` + volumeEach + `mv -- "$f" "$1/"; done`
	volumeBack = `set -e; cd ` + helperMount + `; [ -d "$1" ] || exit 3; ` + volumeEach + `rm -rf -- "$f"; done; ` +
		volumeReturn + `read u g m < "$1.root"; chown "$u:$g" .; chmod "$m" .; rm -f "$1.root"`
	volumeUnaside = `set -e; cd ` + helperMount + `; if [ -d "$1" ]; then ` + volumeReturn + `fi; rm -f "$1.root"`
	volumeDrop    = `cd ` + helperMount + ` && rm -rf -- "$1" "$1.root"`
	// volumeLeftover exits 4 when the volume holds the old contents of a
	// restore that did not finish.
	volumeLeftover = `cd ` + helperMount + ` || exit 1; for f in .windlass-replaced-*; do [ -e "$f" ] && exit 4; done; exit 0`
)

// volumeHoldPrefix starts the name of the directory a restore keeps a
// volume's old contents in.
const volumeHoldPrefix = ".windlass-replaced-"

// putVolumes puts each volume of vols back from the volume tar at src. On a
// failure every volume it changed is undone, and the error says if one could
// not be.
func (l *Local) putVolumes(ctx context.Context, project, src string, vols []archivedVolume) ([]putVolume, error) {
	var done []putVolume
	for _, v := range vols {
		p, err := l.putVolume(ctx, project, src, v)
		if err != nil {
			if p != nil {
				done = append(done, *p)
			}
			return nil, l.undoVolumes(ctx, done, fmt.Errorf("volume %s: %w", v.Key, err))
		}
		done = append(done, *p)
	}
	return done, nil
}

// putVolume moves the volume's contents aside, or creates it when Docker has
// none, and copies the archive's entries in. A non-nil putVolume says what
// to undo, even with an error.
func (l *Local) putVolume(ctx context.Context, project, src string, v archivedVolume) (*putVolume, error) {
	cli, err := l.helperReady(ctx)
	if err != nil {
		return nil, err
	}
	p := &putVolume{v: v}
	_, err = cli.VolumeInspect(ctx, v.Name, client.VolumeInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
		if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{
			Name: v.Name, Driver: v.Driver, DriverOpts: v.DriverOpts, Labels: v.Labels,
		}); err != nil {
			return nil, fmt.Errorf("create it: %w", err)
		}
		p.created = true
	case err != nil:
		return nil, err
	default:
		// A deploy may have started a service since the restore checked.
		if err := volumeUsers(ctx, cli, v.Name, project); err != nil {
			return nil, err
		}
		token := make([]byte, 6)
		if _, err := rand.Read(token); err != nil {
			return nil, err
		}
		hold := volumeHoldPrefix + hex.EncodeToString(token)
		if err := l.volumeRun(ctx, v.Name, "sh", "-c", volumeAside, "sh", hold); err != nil {
			var code exitStatus
			if errors.As(err, &code) && code == 3 {
				return nil, fmt.Errorf("move its contents aside: %s is already there", hold)
			}
			// The helper never started, so the script did not run.
			if errors.Is(err, errNoHelper) {
				return nil, fmt.Errorf("move its contents aside: %w", err)
			}
			// The script stops at its first failure, so some contents may
			// be in hold already; undo moves them back.
			p.hold = hold
			return p, fmt.Errorf("move its contents aside: %w", err)
		}
		p.hold = hold
	}
	h, err := l.newVolumeHelper(ctx, v.Name, false, nil)
	if err != nil {
		return p, err
	}
	defer h.close()
	in, err := os.Open(src) // #nosec G304 -- src is a temp file this restore created in the backups dir
	if err != nil {
		return p, err
	}
	defer in.Close()
	pr, pw := io.Pipe()
	var sent volumeCount
	p.copying = true
	go func() { pw.CloseWithError(volumeEntries(in, pw, v.Key, &sent)) }()
	_, err = h.cli.CopyToContainer(ctx, h.id, client.CopyToContainerOptions{
		DestinationPath: "/", Content: pr, CopyUIDGID: false,
	})
	_ = pr.CloseWithError(errors.New("copy ended"))
	if err != nil {
		return p, fmt.Errorf("copy it in through Docker: %w", err)
	}
	// The old contents are dropped once the restore is done, so the copy is
	// read back first: an engine can answer a copy as done without writing
	// it, as rootless Podman does.
	got, err := h.countVolume(ctx)
	if err != nil {
		return p, fmt.Errorf("read it back through Docker: %w", err)
	}
	if got != sent {
		return p, fmt.Errorf("Docker reported the copy done, but the volume holds %d entries and %s where the backup has %d and %s",
			got.entries, humanBytes(uint64(got.bytes)), sent.entries, humanBytes(uint64(sent.bytes))) // #nosec G115 -- sizes are non-negative
	}
	return p, nil
}

// volumeCount is the entries below a volume's top directory and the bytes
// of its regular files.
type volumeCount struct {
	entries int
	bytes   int64
}

func (c *volumeCount) add(hdr *tar.Header) {
	c.entries++
	if hdr.Typeflag == tar.TypeReg {
		c.bytes += hdr.Size
	}
}

// inHold reports whether rel, a path inside a volume, is a restore's hold
// directory, its record, or under one.
func inHold(rel string) bool {
	top, _, _ := strings.Cut(rel, "/")
	return strings.HasPrefix(top, volumeHoldPrefix)
}

// countVolume counts what the helper's volume holds, leaving out its top
// directory and any hold directory with its record.
func (h *fileHelper) countVolume(ctx context.Context) (volumeCount, error) {
	var c volumeCount
	rc, err := h.copyOut(ctx, ".")
	if err != nil {
		return c, err
	}
	defer rc.Close()
	base := path.Base(helperMount)
	tr := tar.NewReader(ctxReader{ctx, rc})
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return c, nil
		}
		if err != nil {
			return c, err
		}
		// Docker names entries windlass-host/...; Podman /... .
		name := path.Clean(hdr.Name)
		var rel string
		switch {
		case name == base || name == "/":
			continue
		case strings.HasPrefix(name, "/"):
			rel = name[1:]
		case strings.HasPrefix(name, base+"/"):
			rel = name[len(base)+1:]
		default:
			return c, fmt.Errorf("unexpected entry %q", hdr.Name)
		}
		if inHold(rel) {
			continue
		}
		c.add(hdr)
	}
}

// volumeEntries writes the entries of key from the volume tar at r to w as
// the volume helper's paths. setuid and setgid bits are dropped, as for
// owned files. An entry at the hold directory's name is refused, since the
// copy would land among the old contents.
func volumeEntries(r io.Reader, w io.Writer, key string, sent *volumeCount) error {
	prefix := volumePrefix(key)
	base := path.Base(helperMount)
	rename := func(name string) (string, bool) {
		if name == prefix {
			return base, true
		}
		if rest, ok := strings.CutPrefix(name, prefix+"/"); ok {
			return base + "/" + rest, true
		}
		return "", false
	}
	tw := tar.NewWriter(w)
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name, ok := rename(path.Clean(hdr.Name))
		if !ok || hdr.PAXRecords[volumeRecord] != key {
			continue
		}
		// A backup keeps old contents a restore left in the volume, as they
		// may be the only copy; a restore never puts them back, where they
		// would pass for an unfinished restore, or meet its own hold.
		if inHold(strings.TrimPrefix(name, base+"/")) {
			continue
		}
		link := hdr.Linkname
		if hdr.Typeflag == tar.TypeLink {
			if link, ok = rename(path.Clean(hdr.Linkname)); !ok {
				return fmt.Errorf("archive has a hard link %q to %q outside its volume", hdr.Name, hdr.Linkname)
			}
		}
		out := &tar.Header{
			Typeflag: hdr.Typeflag, Name: name, Linkname: link, Size: hdr.Size,
			Mode: hdr.Mode & 0o1777, Uid: hdr.Uid, Gid: hdr.Gid, ModTime: hdr.ModTime,
			Format: tar.FormatPAX,
		}
		if err := tw.WriteHeader(out); err != nil {
			return err
		}
		if name != base {
			sent.add(out)
		}
		if hdr.Typeflag == tar.TypeReg && hdr.Size > 0 {
			if _, err := io.CopyN(tw, tr, hdr.Size); err != nil {
				return err
			}
		}
	}
	return tw.Close()
}

// undoVolumes puts back each volume of done as it was before the restore,
// newest first, and returns cause with anything it could not undo.
func (l *Local) undoVolumes(ctx context.Context, done []putVolume, cause error) error {
	ctx = context.WithoutCancel(ctx)
	var errs []error
	for _, p := range slices.Backward(done) {
		var err error
		switch {
		case p.created:
			var cli *client.Client
			if cli, err = l.docker(); err == nil {
				_, err = cli.VolumeRemove(ctx, p.v.Name, client.VolumeRemoveOptions{})
			}
		case p.hold != "" && p.copying:
			err = l.volumeRun(ctx, p.v.Name, "sh", "-c", volumeBack, "sh", p.hold)
		case p.hold != "":
			err = l.volumeRun(ctx, p.v.Name, "sh", "-c", volumeUnaside, "sh", p.hold)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("volume %s may be part restored; its old contents are in %s inside it: %w",
				p.v.Name, p.hold, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%w; %w", cause, errors.Join(errs...))
	}
	return cause
}

// dropVolumeHolds deletes the old contents each volume kept aside. A
// failure leaves them in the volume, named in the error.
func (l *Local) dropVolumeHolds(ctx context.Context, done []putVolume) error {
	ctx = context.WithoutCancel(ctx)
	var errs []error
	for _, p := range done {
		if p.hold == "" {
			continue
		}
		if err := l.volumeRun(ctx, p.v.Name, "sh", "-c", volumeDrop, "sh", p.hold); err != nil {
			errs = append(errs, fmt.Errorf("volume %s: %s: %w", p.v.Name, p.hold, err))
		}
	}
	return errors.Join(errs...)
}
