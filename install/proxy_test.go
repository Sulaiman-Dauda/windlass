package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// proxyEnvFromInstaller returns the -e NAME=1 settings on the socket proxy's
// ExecStart line in install.sh, sorted.
func proxyEnvFromInstaller(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(l, "ExecStart=/usr/bin/docker run") && strings.Contains(l, "--name windlass-docker-proxy") {
			line = l
		}
	}
	if line == "" {
		t.Fatal("proxy ExecStart not found in install.sh")
	}
	var env []string
	for _, m := range regexp.MustCompile(`-e ([A-Z_]+)=1\b`).FindAllStringSubmatch(line, -1) {
		env = append(env, m[1])
	}
	slices.Sort(env)
	return env
}

// proxyEnvFromCompose returns the docker-proxy service's settings that are 1
// in the container install's compose file, sorted.
func proxyEnvFromCompose(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("docker-compose.install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Environment map[string]any `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(src, &doc); err != nil {
		t.Fatal(err)
	}
	svc, ok := doc.Services["docker-proxy"]
	if !ok {
		t.Fatal("docker-proxy service not found in docker-compose.install.yaml")
	}
	var env []string
	for name, v := range svc.Environment {
		switch v {
		case 1, "1":
			env = append(env, name)
		}
	}
	slices.Sort(env)
	return env
}

// TestProxyAllowsRegistryLogin checks both installs let docker login reach
// POST /auth through the socket proxy (#182), and that they open the same
// API sections.
func TestProxyAllowsRegistryLogin(t *testing.T) {
	host := proxyEnvFromInstaller(t)
	container := proxyEnvFromCompose(t)
	if !slices.Contains(host, "AUTH") {
		t.Errorf("install.sh proxy does not set AUTH=1, so docker login gets 403 from /auth: %v", host)
	}
	if !slices.Contains(container, "AUTH") {
		t.Errorf("docker-compose.install.yaml proxy does not set AUTH: 1: %v", container)
	}
	if !slices.Equal(host, container) {
		t.Errorf("proxy settings differ between installs:\ninstall.sh: %v\ncompose:    %v", host, container)
	}
}

// installerVar returns the value of a top-level NAME="value" assignment in
// install.sh.
func installerVar(t *testing.T, src, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `="([^"]*)"$`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("%s not set in install.sh", name)
	}
	return m[1]
}

// systemdBlockScript returns the installer's systemd block as a script that
// writes its units under root/systemd and calls a stub systemctl in root/bin
// that logs to $WL_CALLS.
func systemdBlockScript(t *testing.T, root string) string {
	t.Helper()
	src, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	var block []string
	in := false
	for _, line := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(line, "if [ -d /etc/systemd/system ]; then") {
			in = true
		}
		if in {
			block = append(block, line)
		}
		if in && line == "fi" {
			break
		}
	}
	if len(block) == 0 {
		t.Fatal("systemd block not found in install.sh")
	}

	units := filepath.Join(root, "systemd")
	bin := filepath.Join(root, "bin")
	data := filepath.Join(root, "data")
	for _, dir := range []string{units, bin, filepath.Join(data, "data", "update")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	stub := "#!/bin/sh\necho \"$*\" >> \"$WL_CALLS\"\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(stub), 0o755); err != nil { // #nosec G306 -- stub must be executable to be found on PATH; it lives in t.TempDir
		t.Fatal(err)
	}

	return "set -eu\n" +
		"log() { :; }\nok() { :; }\nwarn() { :; }\n" +
		"DATA_DIR=" + data + "\nBIN=" + filepath.Join(root, "windlass") + "\n" +
		"PROXY_IMAGE=\"" + installerVar(t, string(src), "PROXY_IMAGE") + "\"\n" +
		strings.ReplaceAll(strings.Join(block, "\n"), "/etc/systemd/system", units) + "\n"
}

// runSystemdBlock runs a script from systemdBlockScript with the given UPGRADE.
func runSystemdBlock(t *testing.T, script, bin, calls, upgrade string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", script) // #nosec G204 -- fixed interpreter; script is the installer block under test
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "WL_CALLS=" + calls, "UPGRADE=" + upgrade}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("systemd block failed: %v\n%s", err, out)
	}
}

// TestProxyImagePinnedByDigest checks both installs run the socket proxy from
// one image pinned to a digest, and that the systemd unit pulls it only when
// it is missing instead of on every start. A tag can be moved to a different
// image; a digest cannot.
func TestProxyImagePinnedByDigest(t *testing.T) {
	src, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	// One assignment only: the test feeds this value into the systemd block,
	// so a second one later in the script would go unseen.
	if n := len(regexp.MustCompile(`(?m)^\s*PROXY_IMAGE=`).FindAllString(string(src), -1)); n != 1 {
		t.Fatalf("install.sh assigns PROXY_IMAGE %d times, want once", n)
	}
	ref := installerVar(t, string(src), "PROXY_IMAGE")
	pinned := regexp.MustCompile(`^ghcr\.io/tecnativa/docker-socket-proxy:v[0-9.]+@sha256:[0-9a-f]{64}$`)
	if !pinned.MatchString(ref) {
		t.Fatalf("install.sh PROXY_IMAGE is not pinned to a digest: %q", ref)
	}

	compose, err := os.ReadFile("docker-compose.install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(compose, &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.Services["docker-proxy"].Image; got != ref {
		t.Errorf("docker-compose.install.yaml proxy image %q, want install.sh's %q", got, ref)
	}

	if runtime.GOOS != "linux" {
		t.Skip("installer shell test runs on Linux")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	root := t.TempDir()
	runSystemdBlock(t, systemdBlockScript(t, root), filepath.Join(root, "bin"), filepath.Join(root, "systemctl.log"), "0")
	unit, err := os.ReadFile(filepath.Join(root, "systemd", "windlass-docker-proxy.service")) // #nosec G304 -- path is inside the test's t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	var run, pull string
	pulls := 0
	for _, l := range strings.Split(string(unit), "\n") {
		if strings.Contains(l, "docker-socket-proxy") && !strings.Contains(l, ref) {
			t.Errorf("proxy unit names the image without the pinned digest: %s", l)
		}
		switch {
		case strings.HasPrefix(l, "ExecStart=/usr/bin/docker run"):
			run = l
		case strings.HasPrefix(l, "ExecStartPre=") && strings.Contains(l, "docker pull"):
			pull = l
			pulls++
		}
	}
	if pulls != 1 {
		t.Errorf("proxy unit has %d pull lines, want the one that pulls only a missing image", pulls)
	}
	if !strings.HasSuffix(run, " "+ref) {
		t.Errorf("proxy ExecStart does not run %s: %q", ref, run)
	}
	want := "ExecStartPre=-/bin/sh -c '/usr/bin/docker image inspect " + ref + " >/dev/null 2>&1 || /usr/bin/docker pull " + ref + "'"
	if pull != want {
		t.Errorf("proxy unit should pull only a missing image:\ngot:  %s\nwant: %s", pull, want)
	}
}

// TestRerunRestartsChangedProxy runs the installer's systemd block against a
// stub systemctl and checks that a rerun restarts the proxy only when its unit
// changed. systemctl enable --now leaves a running proxy alone, so without the
// restart a server keeps the old settings until it reboots.
func TestRerunRestartsChangedProxy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("installer shell test runs on Linux")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	root := t.TempDir()
	units := filepath.Join(root, "systemd")
	bin := filepath.Join(root, "bin")
	calls := filepath.Join(root, "systemctl.log")
	script := systemdBlockScript(t, root)
	run := func(upgrade string) []string {
		t.Helper()
		_ = os.Remove(calls)
		runSystemdBlock(t, script, bin, calls, upgrade)
		got, err := os.ReadFile(calls) // #nosec G304 -- path is inside the test's t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(got)), "\n")
	}
	const restartProxy = "restart windlass-docker-proxy"

	// A fresh install starts the proxy and has nothing to restart.
	if got := run("0"); slices.Contains(got, restartProxy) {
		t.Fatalf("fresh install restarted the proxy: %v", got)
	}

	// A rerun with the same unit leaves the running proxy alone.
	if got := run("1"); slices.Contains(got, restartProxy) {
		t.Fatalf("rerun with an unchanged unit restarted the proxy: %v", got)
	}

	// A rerun over an older unit restarts the proxy before the panel, so the
	// panel comes back on the new settings.
	unit := filepath.Join(units, "windlass-docker-proxy.service")
	old, err := os.ReadFile(unit) // #nosec G304 -- path is inside the test's t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("# an older unit\n"+string(old)), 0o600); err != nil { // #nosec G703 -- path is inside the test's t.TempDir
		t.Fatal(err)
	}
	got := run("1")
	i := slices.Index(got, restartProxy)
	if i < 0 {
		t.Fatalf("rerun over a changed unit did not restart the proxy: %v", got)
	}
	if j := slices.Index(got, "restart windlass"); j >= 0 && j < i {
		t.Fatalf("panel restarted before the proxy: %v", got)
	}
}
