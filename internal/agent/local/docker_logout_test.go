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

// `docker login docker.io` keys the login by Hub's index URL, so the check for
// docker.io must see it. index.docker.io is stored under its own name, and
// the index URL belongs to a docker.io credential, not to it.
func TestStoredLoginFindsDockerHubUnderItsIndexURL(t *testing.T) {
	writeDockerConfig(t, "https://index.docker.io/v1/")
	if got, err := storedLogin("docker.io"); err != nil || !got {
		t.Fatalf("storedLogin(docker.io) = %v, %v; want the Docker Hub login to be found", got, err)
	}
	if got, _ := storedLogin("index.docker.io"); got {
		t.Fatal("storedLogin(index.docker.io) took docker.io's login as its own")
	}
	writeDockerConfig(t, "index.docker.io")
	if got, _ := storedLogin("index.docker.io"); !got {
		t.Fatal("storedLogin(index.docker.io) missed a login stored under that name")
	}
}

// A key `docker logout ghcr.io` cannot erase, such as one saved by hand with a
// path or a trailing slash, must not refuse the delete on every retry.
func TestStoredLoginIgnoresKeysLogoutCannotErase(t *testing.T) {
	writeDockerConfig(t, "https://ghcr.io/", "https://ghcr.io/v2/", "GHCR.IO")
	if got, err := storedLogin("ghcr.io"); err != nil || got {
		t.Fatalf("storedLogin(ghcr.io) = %v, %v; want false for keys docker logout does not target", got, err)
	}
}

// With HOME unset the Docker CLI falls back to the account's home directory,
// so the check must too rather than fail every delete.
func TestStoredLoginWithoutHOME(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "")
	t.Setenv("HOME", "")
	if _, err := storedLogin("registry.invalid"); err != nil {
		t.Fatalf("storedLogin with HOME unset = %v; want the passwd home directory used", err)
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

func TestIsDockerHubDefault(t *testing.T) {
	for host, want := range map[string]bool{"docker.io": true, "index.docker.io": false, "registry-1.docker.io": false, "ghcr.io": false, "docker.io.evil.example": false} {
		if got := isDockerHubDefault(host); got != want {
			t.Errorf("isDockerHubDefault(%q) = %v, want %v", host, got, want)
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

// Only docker.io gets the bare logout. For another Hub name it would erase a
// separate docker.io credential's login.
func TestRegistryLogoutOfAnotherHubNameLeavesDockerIoAlone(t *testing.T) {
	root := t.TempDir()
	logPath := filepath.Join(root, "calls.log")
	shim := filepath.Join(root, "docker")
	script := "#!/bin/sh\necho \"$*\" >> \"" + logPath + "\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil { //nolint:gosec // G306: a test shim must be executable
		t.Fatal(err)
	}
	writeDockerConfig(t, "https://index.docker.io/v1/")
	l, err := New(Config{ProjectsDir: root, DockerBin: shim})
	if err != nil {
		t.Fatal(err)
	}
	if err := (dockerLocal{l: l}).RegistryLogout(context.Background(), "registry-1.docker.io"); err != nil {
		t.Fatalf("RegistryLogout(registry-1.docker.io) = %v; want nil", err)
	}
	got, err := os.ReadFile(filepath.Clean(logPath))
	if err != nil {
		t.Fatal(err)
	}
	if calls := strings.TrimSpace(string(got)); calls != "logout registry-1.docker.io" {
		t.Fatalf("docker calls = %q; want only logout registry-1.docker.io", calls)
	}
}
