package local

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeDockerConfig writes a Docker config.json with the given auths keys and points DOCKER_CONFIG at it.
func writeDockerConfig(t *testing.T, keys ...string) {
	t.Helper()
	dir := t.TempDir()
	body := `{"auths":{`
	for i, k := range keys {
		if i > 0 {
			body += ","
		}
		body += `"` + k + `":{"auth":"eA=="}`
	}
	body += `}}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
}

// Docker Hub's login is keyed by its index URL. Logging out of "docker.io" misses it on current Docker, so the check must still see it.
func TestStoredLoginFindsDockerHubUnderItsIndexURL(t *testing.T) {
	writeDockerConfig(t, "https://index.docker.io/v1/")
	for _, host := range []string{"docker.io", "index.docker.io"} {
		got, err := storedLogin(host)
		if err != nil || !got {
			t.Fatalf("storedLogin(%q) = %v, %v; want the Docker Hub login to be found", host, got, err)
		}
	}
}

func TestStoredLoginSeesAHostWithAScheme(t *testing.T) {
	writeDockerConfig(t, "https://ghcr.io")
	if got, _ := storedLogin("ghcr.io"); !got {
		t.Fatal("a login keyed with a scheme was not found")
	}
}

func TestStoredLoginIgnoresOtherHosts(t *testing.T) {
	writeDockerConfig(t, "https://ghcr.io", "https://index.docker.io/v1/")
	if got, _ := storedLogin("registry.example.com"); got {
		t.Fatal("a host with no login was reported as logged in")
	}
}

func TestStoredLoginWithNoConfigIsNotLoggedIn(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	if got, err := storedLogin("ghcr.io"); err != nil || got {
		t.Fatalf("storedLogin with no config = %v, %v; want false, nil", got, err)
	}
}

func TestIsDockerHub(t *testing.T) {
	for host, want := range map[string]bool{"docker.io": true, "index.docker.io": true, "ghcr.io": false, "docker.io.evil.example": false} {
		if got := isDockerHub(host); got != want {
			t.Errorf("isDockerHub(%q) = %v, want %v", host, got, want)
		}
	}
}

// A Docker Hub logout must run both the bare `docker logout` and `docker logout <host>`,
// so a login stored under either name is cleared. The shim records each call and
// empties the config the way a successful logout does, so the post-logout check passes.
func TestRegistryLogoutRunsBothFormsForDockerHub(t *testing.T) {
	root := t.TempDir()
	logPath := filepath.Join(root, "calls.log")
	shim := filepath.Join(root, "docker")
	script := "#!/bin/sh\necho \"$*\" >> \"" + logPath + "\"\necho '{\"auths\":{}}' > \"$DOCKER_CONFIG/config.json\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil { //nolint:gosec // G306: a test shim must be executable
		t.Fatal(err)
	}
	writeDockerConfig(t, "https://index.docker.io/v1/")
	l, err := New(Config{ProjectsDir: root, DockerBin: shim})
	if err != nil {
		t.Fatal(err)
	}
	if err := (dockerLocal{l: l}).RegistryLogout(context.Background(), "docker.io"); err != nil {
		t.Fatalf("RegistryLogout(docker.io) = %v; want nil", err)
	}
	got, err := os.ReadFile(logPath) //nolint:gosec // G304: a file under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if calls := strings.TrimSpace(string(got)); calls != "logout\nlogout docker.io" {
		t.Fatalf("docker calls = %q; want a bare logout then logout docker.io", calls)
	}
}
