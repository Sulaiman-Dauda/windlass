//go:build integration

package local

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/windlass-dev/windlass/internal/agent"
)

// volumeFS is a projects dir on a real Docker host and a fresh volume name
// that is removed when the test ends. A volume helper needs no more than
// Docker and the helper image, so it runs under rootless Docker and Podman.
func volumeFS(t *testing.T) (fsLocal, context.Context, string) {
	t.Helper()
	l, err := New(Config{ProjectsDir: filepath.Join(t.TempDir(), "projects")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	cli, err := l.helperReady(ctx)
	if err != nil {
		if errors.Is(err, errNoHelper) && os.Getenv("CI") == "" {
			t.Skipf("Docker not usable here: %v", err)
		}
		t.Fatal(err)
	}
	name := "windlass-it-" + strings.ToLower(rand.Text()[:10]) + "_uploads"
	t.Cleanup(func() {
		_, _ = cli.VolumeRemove(context.Background(), name, client.VolumeRemoveOptions{Force: true})
	})
	return fsLocal{l}, ctx, name
}

// volumeState lists every entry of a volume with its type, owner, mode,
// link target and content hash, read through Docker.
func volumeState(t *testing.T, f fsLocal, ctx context.Context, name string) []string {
	t.Helper()
	h, err := f.l.newVolumeHelper(ctx, name, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	rc, err := h.copyOut(ctx, ".")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var out []string
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.New()
		if _, err := io.Copy(sum, tr); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s %c %d:%d %o %s %s", hdr.Name, hdr.Typeflag, hdr.Uid, hdr.Gid,
			hdr.Mode&0o7777, hdr.Linkname, hex.EncodeToString(sum.Sum(nil))[:12]))
	}
	slices.Sort(out)
	return out
}

// U1: a named volume is copied into the archive with its owners, modes and
// links, and a restore puts it back after files are deleted and added, and
// again after the volume itself is removed, with its labels.
func TestVolumeRoundTripRealDocker(t *testing.T) {
	f, ctx, name := volumeFS(t)
	cli, err := f.l.docker()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: map[string]string{"com.example.app": "shop"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.l.volumeRun(ctx, name, "sh", "-c", "cd "+helperMount+" && mkdir -p img/2026 .hidden && "+
		"echo photo > img/2026/a.jpg && ln img/2026/a.jpg img/b.jpg && ln -s 2026/a.jpg img/latest && "+
		"head -c 3000000 /dev/urandom > big.bin && echo secret > .hidden/k && "+
		"chown -R 33:33 img && chmod 0750 img && chmod 0600 .hidden/k"); err != nil {
		t.Fatal(err)
	}
	want := volumeState(t, f, ctx, name)

	if _, err := f.EnsureProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "shop", "compose.yaml", []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "shop", agent.ArchiveReq{Volumes: []agent.ArchiveVolume{{Key: "uploads", Name: name}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Volumes) != 1 || info.Volumes[0].Status != agent.VolumeIncluded || info.Volumes[0].Size < 3000000 {
		t.Fatalf("volumes = %+v", info.Volumes)
	}

	// Delete a file and add one; the restore must undo both.
	if err := f.l.volumeRun(ctx, name, "sh", "-c", "cd "+helperMount+" && rm img/2026/a.jpg && echo new > added"); err != nil {
		t.Fatal(err)
	}
	changed := volumeState(t, f, ctx, name)
	if err := f.RestoreProject(ctx, "shop", info.Path, []string{"uploads"}); err != nil {
		// Rootless Podman answers a copy in as done without writing it.
		// The read-back catches that, and the volume must be as it was.
		if strings.Contains(err.Error(), "reported the copy done") && os.Getenv("CI") == "" {
			if got := volumeState(t, f, ctx, name); !slices.Equal(got, changed) {
				t.Fatalf("after a refused restore:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(changed, "\n"))
			}
			t.Skipf("this engine drops copies in, and the restore put the volume back as it was: %v", err)
		}
		t.Fatal(err)
	}
	if got := volumeState(t, f, ctx, name); !slices.Equal(got, want) {
		t.Fatalf("after restore:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := os.Stat(filepath.Join(f.l.cfg.ProjectsDir, "shop", ".windlass", "volumes")); !os.IsNotExist(err) {
		t.Fatalf("the volume's files reached the project: %v", err)
	}

	// Remove the volume; the restore creates it again.
	if _, err := cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.RestoreProject(ctx, "shop", info.Path, []string{"uploads"}); err != nil {
		t.Fatal(err)
	}
	if got := volumeState(t, f, ctx, name); !slices.Equal(got, want) {
		t.Fatalf("after recreate:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	vi, err := cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if vi.Volume.Labels["com.example.app"] != "shop" {
		t.Fatalf("labels = %v", vi.Volume.Labels)
	}

	// A running container that mounts the volume stops the restore before
	// anything changes, whichever project it belongs to.
	id, err := createHelper(ctx, cli, mount.Mount{Type: mount.TypeVolume, Source: name, Target: helperMount}, []string{"sleep", "300"})
	if err != nil {
		t.Fatal(err)
	}
	defer removeHelper(ctx, cli, id)
	if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "shop", "compose.yaml", []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = f.RestoreProject(ctx, "shop", info.Path, []string{"uploads"})
	if err == nil || !strings.Contains(err.Error(), "uses volume") {
		t.Fatalf("restore with the volume in use = %v", err)
	}
	if got, _ := f.ReadFile(ctx, "shop", "compose.yaml"); string(got) != "changed\n" {
		t.Fatalf("compose.yaml = %q; the refused restore changed the project", got)
	}
}

// A volume Docker does not have is left out with a reason, and the copy
// does not create it.
func TestMissingVolumeIsSkippedRealDocker(t *testing.T) {
	f, ctx, name := volumeFS(t)
	if _, err := f.EnsureProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "shop", agent.ArchiveReq{Volumes: []agent.ArchiveVolume{{Key: "uploads", Name: name}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Volumes) != 1 || info.Volumes[0].Status != agent.VolumeSkipped || !strings.Contains(info.Volumes[0].Reason, "no volume") {
		t.Fatalf("volumes = %+v", info.Volumes)
	}
	cli, _ := f.l.docker()
	if _, err := cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); !cerrdefs.IsNotFound(err) {
		t.Fatalf("inspect = %v; the backup created the volume", err)
	}
}

// A restore refuses a volume another project claims: by its compose label,
// or by a stopped container from outside the project that mounts it.
// Nothing changes either way.
func TestRestoreRefusesAnotherProjectsVolumeRealDocker(t *testing.T) {
	f, ctx, name := volumeFS(t)
	cli, err := f.l.docker()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name}); err != nil {
		t.Fatal(err)
	}
	if err := f.l.volumeRun(ctx, name, "sh", "-c", "echo mine > "+helperMount+"/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.EnsureProject(ctx, "shop"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "shop", "compose.yaml", []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := f.ArchiveProject(ctx, "shop", agent.ArchiveReq{Volumes: []agent.ArchiveVolume{{Key: "uploads", Name: name}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(ctx, "shop", "compose.yaml", []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := volumeState(t, f, ctx, name)
	refused := func(what, msg string) {
		t.Helper()
		err := f.RestoreProject(ctx, "shop", info.Path, []string{"uploads"})
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("%s: restore = %v, want %q", what, err, msg)
		}
		if got, _ := f.ReadFile(ctx, "shop", "compose.yaml"); string(got) != "changed\n" {
			t.Fatalf("%s: compose.yaml = %q; the refused restore changed the project", what, got)
		}
		if got := volumeState(t, f, ctx, name); !slices.Equal(got, want) {
			t.Fatalf("%s: the volume changed", what)
		}
	}

	// A stopped container from another project mounts it.
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: copyHelperImage, Cmd: []string{"true"},
			Labels: map[string]string{labelComposeProject: "blog"}},
		HostConfig: &container.HostConfig{NetworkMode: "none",
			Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: name, Target: "/data"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	refused("stopped container", "not in project shop")
	removeHelper(ctx, cli, created.ID)

	// The same container in this project does not stop it.
	created, err = cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: copyHelperImage, Cmd: []string{"true"},
			Labels: map[string]string{labelComposeProject: "shop"}},
		HostConfig: &container.HostConfig{NetworkMode: "none",
			Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: name, Target: "/data"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.l.checkVolumesFree(ctx, "shop", []archivedVolume{{Key: "uploads", Name: name}}); err != nil {
		t.Fatalf("a stopped container in this project: %v", err)
	}
	removeHelper(ctx, cli, created.ID)

	// The volume Docker has is labelled for another project.
	if _, err := cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: map[string]string{labelComposeProject: "blog"}}); err != nil {
		t.Fatal(err)
	}
	if err := f.l.volumeRun(ctx, name, "sh", "-c", "echo mine > "+helperMount+"/a"); err != nil {
		t.Fatal(err)
	}
	refused("labelled volume", "belongs to project blog")
}
