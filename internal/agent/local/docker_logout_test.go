package local

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// RegistryLogout runs the real `docker logout` CLI. The shim records its
// arguments, and fails with a message when a "fail" file sits beside it, so
// both the success path and the error the admin will read can be checked.
func TestRegistryLogoutRunsDockerLogoutForTheHost(t *testing.T) {
	root := t.TempDir()
	docker := filepath.Join(root, "docker")
	script := "#!/bin/sh\necho \"$*\" > \"" + filepath.Join(root, "args") + "\"\n" +
		"if [ -f \"" + filepath.Join(root, "fail") + "\" ]; then echo boom >&2; exit 1; fi\nexit 0\n"
	if err := os.WriteFile(docker, []byte(script), 0o755); err != nil { //nolint:gosec // G306: a test shim must be executable
		t.Fatal(err)
	}
	l, err := New(Config{ProjectsDir: filepath.Join(root, "projects"), DockerBin: docker})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := l.Docker().RegistryLogout(ctx, "ghcr.io"); err != nil {
		t.Fatalf("logout: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "args")) //nolint:gosec // G304: a file under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "logout ghcr.io" {
		t.Errorf("docker was called with %q, want %q", strings.TrimSpace(string(got)), "logout ghcr.io")
	}

	if err := os.WriteFile(filepath.Join(root, "fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err = l.Docker().RegistryLogout(ctx, "ghcr.io")
	if err == nil || !strings.Contains(err.Error(), "docker logout ghcr.io") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("failing logout error = %v, want the host and docker's output", err)
	}

	if err := l.Docker().RegistryLogout(ctx, "--help"); err == nil {
		t.Error("a host beginning with a dash must be refused, not passed to docker as a flag")
	}
}
