package local

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/policy"
)

// compose config prints short and long syntax alike and interpolates
// ${VAR}, so the policy check sees the same settings whichever way a file
// is written. This runs the real docker compose config, which reads files
// only and needs no daemon.
func TestComposeConfigFeedsThePolicyCheck(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skipf("docker compose is not installed: %v", err)
	}
	cases := []struct {
		name    string
		compose string
		env     string
		want    []string
	}{
		{"short syntax", `services:
  web:
    image: postgres:16
    privileged: true
    cap_add: [SYS_ADMIN, CHOWN]
    devices: ["/dev/fuse:/dev/fuse"]
    pid: host
    security_opt: ["seccomp:unconfined"]
    ports: ["5432:5432", "127.0.0.1:6000:6000"]
    volumes: ["/var/run/docker.sock:/var/run/docker.sock:ro", "./data:/data", "/srv/media:/media", "/etc/localtime:/etc/localtime:ro"]
`, "", []string{"privileged:web", "host-pid:web", "cap-add:web", "devices:web", "docker-socket:web", "host-path:web",
			"unconfined:web", "database-port:web", "egress:web"}},
		{"long syntax", `services:
  web:
    image: postgres:16
    cap_add:
      - CAP_NET_ADMIN
    devices:
      - source: /dev/kvm
        target: /dev/kvm
        permissions: rwm
    ports:
      - target: 5432
        published: "5432"
        host_ip: 0.0.0.0
    volumes:
      - type: bind
        source: /var/run/docker.sock
        target: /var/run/docker.sock
      - type: bind
        source: ./data
        target: /data
      - type: volume
        source: db
        target: /var/lib/postgresql/data
    networks: [private]
networks:
  private:
    internal: true
volumes:
  db: {}
`, "", []string{"cap-add:web", "devices:web", "docker-socket:web", "database-port:web"}},
		{"interpolated", `services:
  web:
    image: ${DB_IMAGE}
    network_mode: ${MODE}
    ports: ["${DB_PORT}:5432"]
    volumes: ["${MEDIA}:/media"]
    build:
      context: .
      args:
        TOKEN: ${BUILD_TOKEN}
`, "DB_IMAGE=postgres:16\nMODE=bridge\nDB_PORT=5432\nMEDIA=/srv/media\nBUILD_TOKEN=ghp_" + "aB3dE5fG7hJ9kL2mN4pQ6rS8tU0vW1xYzaB3\n",
			[]string{"host-path:web", "database-port:web", "egress:web", "secret:web"}},
		{"ordinary file", `services:
  web:
    image: nginx
    cap_add: [NET_BIND_SERVICE]
    ports: ["80:80", "443:443"]
    volumes: ["./html:/usr/share/nginx/html:ro", "/etc/localtime:/etc/localtime:ro"]
  db:
    image: postgres:16
    ports: ["127.0.0.1:5432:5432"]
    networks: [private]
networks:
  private:
    internal: true
`, "", []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projects := t.TempDir()
			dir := filepath.Join(projects, "app")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(tc.compose), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(tc.env), 0o600); err != nil {
				t.Fatal(err)
			}
			l, err := New(Config{ProjectsDir: projects, DockerBin: "docker"})
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := l.Compose().Config(context.Background(), "app")
			if err != nil {
				t.Fatal(err)
			}
			// The file only: secrets interpolated from .env are not in it.
			got := []string{}
			for _, f := range policy.Check(cfg, []policy.File{{Name: "compose.yaml", Data: []byte(tc.compose)}}) {
				got = append(got, f.Key)
			}
			slices.Sort(got)
			want := slices.Clone(tc.want)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("findings = %v, want %v\nservice: %+v", got, want, cfg.Services["web"])
			}
		})
	}
}

// A field in a shape the parser does not expect costs that field only:
// compose config still succeeds, so the deploy goes on.
func TestHostAccessToleratesOddShapes(t *testing.T) {
	var rs agent.ResolvedService
	services, internal := readHostAccess([]byte(`{"services":{"web":{"privileged":"yes","cap_add":"SYS_ADMIN",
		"devices":["/dev/fuse:/dev/fuse",{"source":"/dev/kvm"},7],"pid":"host"}},"networks":{"n":{"internal":"maybe"},"m":{"internal":true}}}`))
	hostAccess(&rs, services["web"], []byte(`"./src"`))
	if rs.Privileged || rs.CapAdd != nil || rs.Pid != "host" || !slices.Equal(rs.Devices, []string{"/dev/fuse", "/dev/kvm"}) {
		t.Errorf("service = %+v", rs)
	}
	if internal["n"] || !internal["m"] {
		t.Errorf("internal = %v", internal)
	}
}

// GitTracked lists every tracked file of that exact name in a checkout,
// and nothing for a project without one.
func TestGitTracked(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	projects := t.TempDir()
	src := filepath.Join(projects, "app", "src")
	for _, dir := range []string{filepath.Join(src, "config"), filepath.Join(projects, "upload")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{".env", "config/.env", ".env.example", "ignored/.env"} {
		p := filepath.Join(src, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("A=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", ".env", "config/.env", ".env.example"}} {
		cmd := exec.Command(gitBin, args...) //nolint:gosec // G204: the test drives git directly
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	l, err := New(Config{ProjectsDir: projects})
	if err != nil {
		t.Fatal(err)
	}
	h := hostLocal{l}
	ctx := context.Background()
	got, err := h.GitTracked(ctx, "app", ".env")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"src/.env", "src/config/.env"}) {
		t.Errorf("tracked = %v", got)
	}
	if got, err := h.GitTracked(ctx, "upload", ".env"); err != nil || len(got) != 0 {
		t.Errorf("project without a checkout: %v, %v", got, err)
	}
	for _, bad := range []string{"", "-x", "*", "a/b"} {
		if _, err := h.GitTracked(ctx, "app", bad); err == nil {
			t.Errorf("name %q was accepted", bad)
		}
	}
}
