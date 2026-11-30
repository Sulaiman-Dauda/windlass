package local

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// The file helper reaches files in a project that the panel's own user
// cannot: a database directory a container owns (uid 999, mode 0700) is the
// usual case. Docker already has the rights, so the helper is a busybox
// container (copyHelperImage) that bind-mounts one host directory at
// helperMount. Copies go through the archive API on a container that is
// created and never started: GET and PUT archive keep each file's owner and
// mode, and no process runs with the files mounted. Deleting and moving need
// a process, so those start a container that runs one busybox command and
// exits. Every container has no network and is removed when done.

// helperMount is where a helper mounts its host directory. busybox has no
// such directory, so nothing of the image's own is shadowed or reachable
// through the mount.
const helperMount = "/windlass-host"

// errNoHelper wraps every reason the helper cannot be used, so callers can
// fall back to skipping the paths it was meant for.
var errNoHelper = errors.New("the Docker file helper is not available")

// helperUsable reports why the helper cannot run on this host, or nil. Under
// rootless Docker or user-namespace remapping a container's root is not the
// host's, so ids in an archive would come back shifted.
func (l *Local) helperUsable(ctx context.Context) error {
	cli, err := l.helperReady(ctx)
	if err != nil {
		return err
	}
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return fmt.Errorf("%w: %w", errNoHelper, err)
	}
	for _, opt := range info.Info.SecurityOptions {
		if strings.Contains(opt, "name=rootless") || strings.Contains(opt, "name=userns") {
			return fmt.Errorf("%w: Docker runs rootless or with user namespaces, which change file owners", errNoHelper)
		}
	}
	return nil
}

// helperReady returns the Docker client once the helper image is on the
// host. A volume helper needs no more: its files never leave Docker, so the
// ids it copies out are the ids it copies back, rootless or not.
func (l *Local) helperReady(ctx context.Context) (*client.Client, error) {
	cli, err := l.docker()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNoHelper, err)
	}
	if err := ensureHelperImage(ctx, cli); err != nil {
		return nil, fmt.Errorf("%w: %w", errNoHelper, err)
	}
	return cli, nil
}

// ensureHelperImage pulls the pinned helper image when the host lacks it.
func ensureHelperImage(ctx context.Context, cli *client.Client) error {
	if _, err := cli.ImageInspect(ctx, copyHelperImage); err == nil {
		return nil
	}
	pull, err := cli.ImagePull(ctx, copyHelperImage, client.ImagePullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", copyHelperImage, err)
	}
	err = pull.Wait(ctx)
	_ = pull.Close()
	if err != nil {
		return fmt.Errorf("pull %s: %w", copyHelperImage, err)
	}
	return nil
}

// helperPath turns a slash path relative to the mounted directory into the
// helper's path for it. Absolute paths and any ".." are refused.
func helperPath(rel string) (string, error) {
	clean := path.Clean(filepath.ToSlash(rel))
	if clean == "." {
		return helperMount, nil
	}
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("helper path %q is outside its directory", rel)
	}
	return helperMount + "/" + clean, nil
}

// fileHelper is a created, never started helper container with hostDir
// mounted at helperMount.
type fileHelper struct {
	cli     *client.Client
	id      string
	hostDir string
	cmd     []string
}

// newFileHelper creates a helper over hostDir, an absolute host path, and
// checks it sees the same directory. readOnly mounts it read-only, which a
// copy out wants and a copy in cannot use. cmd is what run starts; copies
// leave it nil. The caller must call close.
func (l *Local) newFileHelper(ctx context.Context, hostDir string, readOnly bool, cmd []string) (*fileHelper, error) {
	if err := l.helperUsable(ctx); err != nil {
		return nil, err
	}
	cli, err := l.docker()
	if err != nil {
		return nil, err
	}
	id, err := createHelper(ctx, cli, mount.Mount{
		Type: mount.TypeBind, Source: hostDir, Target: helperMount, ReadOnly: readOnly,
		// A mount under the directory is not followed into, so nothing
		// outside hostDir is reachable through it.
		BindOptions: &mount.BindOptions{NonRecursive: true},
	}, cmd)
	if err != nil {
		return nil, err
	}
	h := &fileHelper{cli: cli, id: id, hostDir: hostDir, cmd: cmd}
	if err := h.sameDir(ctx); err != nil {
		h.close()
		return nil, err
	}
	return h, nil
}

// createHelper creates a helper container with m, whose Target is
// helperMount, as its one mount.
func createHelper(ctx context.Context, cli *client.Client, m mount.Mount, cmd []string) (string, error) {
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:  copyHelperImage,
			Cmd:    cmd,
			User:   "0:0",
			Labels: map[string]string{"windlass.helper": "files"},
		},
		HostConfig: &container.HostConfig{
			NetworkMode: "none",
			Mounts:      []mount.Mount{m},
		},
	})
	if err != nil {
		return "", fmt.Errorf("%w: create: %w", errNoHelper, err)
	}
	return created.ID, nil
}

// removeHelper removes a helper container even when ctx has ended.
func removeHelper(ctx context.Context, cli *client.Client, id string) {
	rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_, _ = cli.ContainerRemove(rm, id, client.ContainerRemoveOptions{Force: true})
}

func (h *fileHelper) close() { removeHelper(context.Background(), h.cli, h.id) }

// sameDir checks the helper sees the directory the panel does. When the
// panel runs in a container its paths need not exist on the host, and a
// bind mount would then show a different directory or none. A marker file
// with a random token is written here and read back through Docker; a
// timestamp would change under any write to the directory.
func (h *fileHelper) sameDir(ctx context.Context) error {
	marker, err := os.CreateTemp(h.hostDir, ".windlass-helper-*")
	if err != nil {
		return err
	}
	name := marker.Name()
	defer os.Remove(name)
	token := rand.Text()
	_, err = marker.WriteString(token)
	if cerr := marker.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	different := fmt.Errorf("%w: Docker sees a different directory at %s; is the panel in a container?", errNoHelper, h.hostDir)
	rc, err := h.copyOut(ctx, filepath.Base(name))
	if err != nil {
		return fmt.Errorf("%w: %w", different, err)
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	if _, err := tr.Next(); err != nil {
		return different
	}
	got, err := io.ReadAll(io.LimitReader(tr, int64(len(token))+1))
	if err != nil || string(got) != token {
		return different
	}
	return nil
}

// copyOut returns a tar of rel, a slash path under the mounted directory.
// Entry names start with rel's last element, as the archive API writes them.
func (h *fileHelper) copyOut(ctx context.Context, rel string) (io.ReadCloser, error) {
	p, err := helperPath(rel)
	if err != nil {
		return nil, err
	}
	res, err := h.cli.CopyFromContainer(ctx, h.id, client.CopyFromContainerOptions{SourcePath: p})
	if err != nil {
		return nil, fmt.Errorf("copy %s out through Docker: %w", rel, err)
	}
	return res.Content, nil
}

// copyIn extracts the tar r into dir, a slash path under the mounted
// directory, keeping the owners and modes the tar records.
func (h *fileHelper) copyIn(ctx context.Context, dir string, r io.Reader) error {
	p, err := helperPath(dir)
	if err != nil {
		return err
	}
	_, err = h.cli.CopyToContainer(ctx, h.id, client.CopyToContainerOptions{
		DestinationPath: p, Content: r, CopyUIDGID: false,
	})
	if err != nil {
		return fmt.Errorf("copy into %s through Docker: %w", dir, err)
	}
	return nil
}

// helperRun runs one busybox command in a helper over hostDir and waits for
// it. args name paths with helperMount already applied.
func (l *Local) helperRun(ctx context.Context, hostDir string, args ...string) error {
	h, err := l.newFileHelper(ctx, hostDir, false, args)
	if err != nil {
		return err
	}
	defer h.close()
	return h.run(ctx)
}

// run starts the helper's command and waits for it to exit.
func (h *fileHelper) run(ctx context.Context) error {
	// The wait ends with run, and its result is drained, so a wait that run
	// no longer needs holds no goroutine or connection.
	waitCtx, cancel := context.WithCancel(ctx)
	wait := h.cli.ContainerWait(waitCtx, h.id, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	defer func() {
		cancel()
		go func() {
			select {
			case <-wait.Result:
			case <-wait.Error:
			}
		}()
	}()
	if _, err := h.cli.ContainerStart(ctx, h.id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("%w: start: %w", errNoHelper, err)
	}
	// Podman's wait can miss an exit that comes before it is listening, so
	// the container's state is read too.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case res := <-wait.Result:
			return h.exited(res.StatusCode)
		case err := <-wait.Error:
			return fmt.Errorf("%s through Docker: %w", h.cmd[0], err)
		case <-tick.C:
			res, err := h.cli.ContainerInspect(ctx, h.id, client.ContainerInspectOptions{})
			if err != nil {
				continue
			}
			if st := res.Container.State; st != nil && (st.Status == container.StateExited || st.Status == container.StateDead) {
				return h.exited(int64(st.ExitCode))
			}
		}
	}
}

func (h *fileHelper) exited(code int64) error {
	if code != 0 {
		return fmt.Errorf("%s through Docker: %w", h.cmd[0], exitStatus(code))
	}
	return nil
}

// exitStatus is a helper command's non-zero exit status.
type exitStatus int64

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int64(e)) }

// helperRemove deletes rels, slash paths under hostDir, as root. busybox rm
// does not follow links, and a link in a path's middle resolves inside the
// helper, never to the host. hostDir may be the projects dir, when a whole
// project or restore dir goes, so callers pass one top-level name there.
func (l *Local) helperRemove(ctx context.Context, hostDir string, rels ...string) error {
	if len(rels) == 0 {
		return nil
	}
	args := []string{"rm", "-rf", "--"}
	for _, rel := range rels {
		p, err := helperPath(rel)
		if err != nil {
			return err
		}
		if p == helperMount {
			return errors.New("the helper does not remove its whole directory")
		}
		args = append(args, p)
	}
	return l.helperRun(ctx, hostDir, args...)
}

// helperMove renames from to to, slash paths under hostDir, as root. A
// directory another user owns cannot be moved to a new parent by the panel,
// since the move rewrites the directory's own "..". A missing from returns
// fs.ErrNotExist.
func (l *Local) helperMove(ctx context.Context, hostDir, from, to string) error {
	src, err := helperPath(from)
	if err != nil {
		return err
	}
	dst, err := helperPath(to)
	if err != nil {
		return err
	}
	if slices.Contains([]string{src, dst}, helperMount) {
		return errors.New("the helper does not move its whole directory")
	}
	err = l.helperRun(ctx, hostDir, "sh", "-c",
		`[ -e "$1" ] || [ -L "$1" ] || exit 3; exec mv -f -- "$1" "$2"`, "sh", src, dst)
	var code exitStatus
	if errors.As(err, &code) && code == 3 {
		return fmt.Errorf("%s: %w", from, fs.ErrNotExist)
	}
	return err
}
