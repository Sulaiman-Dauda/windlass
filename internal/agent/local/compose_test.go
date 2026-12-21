package local

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
)

// A rollback layers compose.rollback.yaml over the project's own file,
// which may be compose.yml. Naming compose.yaml regardless failed every
// rollback of such a project.
func TestUpNamesTheProjectsOwnComposeFile(t *testing.T) {
	root := t.TempDir()
	docker := filepath.Join(root, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\necho \"$*\" > args\n"), 0o755); err != nil { //nolint:gosec // G306: a test shim must be executable
		t.Fatal(err)
	}
	projects := filepath.Join(root, "projects")
	l, err := New(Config{ProjectsDir: projects, DockerBin: docker})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		files []string
		extra []string
		want  string
	}{
		{[]string{"compose.yml"}, []string{"compose.rollback.yaml"}, "compose -p app -f compose.yml -f compose.rollback.yaml up -d --quiet-pull"},
		{[]string{"compose.yaml"}, []string{"compose.rollback.yaml"}, "compose -p app -f compose.yaml -f compose.rollback.yaml up -d --quiet-pull"},
		{[]string{"compose.yml"}, []string{"a.yaml", "b.yaml"}, "compose -p app -f compose.yml -f a.yaml -f b.yaml up -d --quiet-pull"},
		{[]string{"compose.yml"}, nil, "compose -p app up -d --quiet-pull"},
		// Compose loads an override file on its own only when no -f is given.
		{[]string{"compose.yaml", "compose.override.yaml"}, []string{"compose.rollback.yaml"},
			"compose -p app -f compose.yaml -f compose.override.yaml -f compose.rollback.yaml up -d --quiet-pull"},
		{[]string{"compose.yaml", "docker-compose.override.yml", "compose.override.yml"}, []string{"compose.rollback.yaml"},
			"compose -p app -f compose.yaml -f compose.override.yml -f compose.rollback.yaml up -d --quiet-pull"},
	} {
		dir := filepath.Join(projects, "app")
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for _, f := range tc.files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("services: {}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		req := agent.ComposeUpReq{Project: "app", ExtraFiles: tc.extra}
		if err := l.Compose().Up(context.Background(), req, func(agent.LogLine) {}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "args")) //nolint:gosec // G304: a file under t.TempDir()
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(got)) != tc.want {
			t.Errorf("%v with %v ran docker %s, want %s", tc.files, tc.extra, strings.TrimSpace(string(got)), tc.want)
		}
	}
}

// COMPOSE_FILE in .env picks the files a plain deploy loads, but Compose
// ignores it once any -f is given, so a rollback has to name those files
// itself or it runs without them, and --remove-orphans removes their services.
func TestUpKeepsComposeFileFromEnv(t *testing.T) {
	root := t.TempDir()
	docker := filepath.Join(root, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\necho \"$*\" > args\n"), 0o755); err != nil { //nolint:gosec // G306: a test shim must be executable
		t.Fatal(err)
	}
	projects := filepath.Join(root, "projects")
	l, err := New(Config{ProjectsDir: projects, DockerBin: docker})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		env, want string
	}{
		{"COMPOSE_FILE=\"compose.yaml:compose.prod.yaml\"\n",
			"compose -p app -f compose.yaml -f compose.prod.yaml -f compose.rollback.yaml up -d --quiet-pull"},
		{"# deploy files\nexport COMPOSE_FILE='compose.yaml;deploy/prod.yaml'\nCOMPOSE_PATH_SEPARATOR=;\n",
			"compose -p app -f compose.yaml -f deploy/prod.yaml -f compose.rollback.yaml up -d --quiet-pull"},
		// Without it, the project file and its override, as before.
		{"APP_ENV=production\n",
			"compose -p app -f compose.yaml -f compose.override.yaml -f compose.rollback.yaml up -d --quiet-pull"},
	} {
		dir := filepath.Join(projects, "app")
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"compose.yaml", "compose.prod.yaml", "compose.override.yaml"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("services: {}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(tc.env), 0o600); err != nil {
			t.Fatal(err)
		}
		req := agent.ComposeUpReq{Project: "app", ExtraFiles: []string{"compose.rollback.yaml"}}
		if err := l.Compose().Up(context.Background(), req, func(agent.LogLine) {}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "args")) //nolint:gosec // G304: a file under t.TempDir()
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(got)) != tc.want {
			t.Errorf(".env %q ran docker %s, want %s", tc.env, strings.TrimSpace(string(got)), tc.want)
		}
	}
}

// Compose is inconsistent about which resource numbers it quotes: cpus comes
// back as a JSON number and mem_limit as a string. Parsing has to accept both
// shapes for either field, or a valid compose file fails to deploy.
func TestComposeConfigAcceptsQuotedAndBareLimits(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		mem     int64
		cpus    float64
	}{
		{"compose emits mem_limit quoted", `{"services":{"api":{"mem_limit":"268435456","cpus":0.5}}}`, 268435456, 0.5},
		{"both bare", `{"services":{"api":{"mem_limit":268435456,"cpus":0.5}}}`, 268435456, 0.5},
		{"both quoted", `{"services":{"api":{"mem_limit":"268435456","cpus":"0.5"}}}`, 268435456, 0.5},
		{"limits absent", `{"services":{"api":{"image":"nginx"}}}`, 0, 0},
		{"empty string", `{"services":{"api":{"mem_limit":""}}}`, 0, 0},
		// Compose applies deploy.resources.limits without Swarm. This is the
		// shape `docker compose config --format json` printed for it.
		{"deploy limits", `{"services":{"api":{"mem_limit":null,"deploy":{"resources":{"limits":{"cpus":0.5,"memory":"67108864"}},"placement":{}}}}}`, 67108864, 0.5},
		{"deploy null", `{"services":{"api":{"mem_limit":"100663296","cpus":0.25,"deploy":null}}}`, 100663296, 0.25},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg composeConfig
			if err := json.Unmarshal([]byte(tc.payload), &cfg); err != nil {
				t.Fatalf("parse compose config: %v", err)
			}
			mem, cpus := cfg.Services["api"].limits()
			if mem != tc.mem {
				t.Errorf("memory = %d, want %d", mem, tc.mem)
			}
			if cpus != tc.cpus {
				t.Errorf("cpus = %v, want %v", cpus, tc.cpus)
			}
		})
	}
}

func TestSubcommandSkipsFiles(t *testing.T) {
	for args, want := range map[string]string{
		"up -d":                        "up",
		"-f compose.yaml -f b.yaml up": "up",
		"pull --ignore-buildable":      "pull",
	} {
		if got := subcommand(strings.Fields(args)); got != want {
			t.Errorf("subcommand(%q) = %q, want %q", args, got, want)
		}
	}
}

// compose config folds env_file values into environment, and prints a key
// set without a value as null.
func TestComposeConfigReadsEnvironment(t *testing.T) {
	var cfg composeConfig
	payload := `{"services":{"web":{"image":"nginx","environment":{"STRIPE_SECRET_KEY":"sk_x","UNSET":null}}}}`
	if err := json.Unmarshal([]byte(payload), &cfg); err != nil {
		t.Fatal(err)
	}
	env := cfg.Services["web"].Environment
	if len(env) != 2 || env["STRIPE_SECRET_KEY"] == nil || *env["STRIPE_SECRET_KEY"] != "sk_x" || env["UNSET"] != nil {
		t.Errorf("environment = %v", env)
	}
}

// From Compose v2.22.0 until v5.5.0, `config --hash` leaves env_file out
// (docker/compose#14001). Versions outside that range hash it the way up does.
func TestEnvFileHashBugRange(t *testing.T) {
	for version, want := range map[string]bool{
		"2.21.0": false, "2.22.0": true, "v2.29.1": true, "2.29.1-desktop.1": true,
		"2.40.3": true, "5.1.3": true, "5.4.9": true, "5.5.0": false, "5.7.0": false,
		"6.0.0": false, "1.29.2": false, "": false, "dev": false,
	} {
		if got := envFileHashBug(version); got != want {
			t.Errorf("envFileHashBug(%q) = %v, want %v", version, got, want)
		}
	}
}

func TestHasNoEnvResolutionFrom2_35(t *testing.T) {
	for version, want := range map[string]bool{
		"2.34.9": false, "2.35.0": true, "v2.40.3": true, "5.1.3": true, "": false, "dev": false,
	} {
		if got := hasNoEnvResolution(version); got != want {
			t.Errorf("hasNoEnvResolution(%q) = %v, want %v", version, got, want)
		}
	}
}

// On an affected Compose, the services that name an env file are the ones
// whose hash cannot match. On a fixed one, or one without
// --no-env-resolution, there are none.
//
// From v2.35.0, where the flag exists, a failed read is an error rather than
// none, which would show every env_file service as drifted.
func TestUnmatchedHashesListsEnvFileServices(t *testing.T) {
	config := `{"services":{"app":{"env_file":[{"path":"/p/.env"}]},"plain":{}}}`
	for _, tc := range []struct {
		version string
		noFlag  bool
		want    map[string]bool
		wantErr bool
	}{
		{"5.1.3", false, map[string]bool{"app": true}, false},
		{"5.5.0", false, nil, false},
		{"2.30.0", true, nil, false},
		{"2.34.9", true, nil, false},
		{"2.35.0", true, nil, true},
		{"5.1.3", true, nil, true},
	} {
		root := t.TempDir()
		docker := filepath.Join(root, "docker")
		script := "#!/bin/sh\ncase \"$*\" in\n" +
			"*'version --short'*) echo " + tc.version + " ;;\n"
		if tc.noFlag {
			script += "*no-env-resolution*) echo 'unknown flag: --no-env-resolution' >&2; exit 1 ;;\n"
		} else {
			script += "*'config --format json --no-env-resolution'*) echo '" + config + "' ;;\n"
		}
		script += "*) exit 2 ;;\nesac\n"
		if err := os.WriteFile(docker, []byte(script), 0o755); err != nil { //nolint:gosec // G306: a test shim must be executable
			t.Fatal(err)
		}
		projects := filepath.Join(root, "projects")
		if err := os.MkdirAll(filepath.Join(projects, "app"), 0o750); err != nil {
			t.Fatal(err)
		}
		l, err := New(Config{ProjectsDir: projects, DockerBin: docker})
		if err != nil {
			t.Fatal(err)
		}
		got, err := l.Compose().UnmatchedHashes(context.Background(), "app", nil)
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), "--no-env-resolution") {
				t.Errorf("%s with a failing read: got %v, %v, want the error", tc.version, got, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.version, err)
		}
		if len(got) != len(tc.want) || (tc.want["app"] && !got["app"]) || got["plain"] {
			t.Errorf("%s: got %v, want %v", tc.version, got, tc.want)
		}
	}
}

// Config names the files Compose loaded, so the policy check scans those
// and not every compose-looking file in the project.
func TestComposeConfigNamesTheFilesItLoaded(t *testing.T) {
	root := t.TempDir()
	docker := filepath.Join(root, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\necho '{\"services\":{}}'\n"), 0o755); err != nil { //nolint:gosec // G306: a test shim must be executable
		t.Fatal(err)
	}
	projects := filepath.Join(root, "projects")
	l, err := New(Config{ProjectsDir: projects, DockerBin: docker})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(projects, "app")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"compose.yaml", "compose.override.yml", "compose.prod.yaml", "compose.old.yaml"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("services: {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		env  string
		want []string
	}{
		{"", []string{"compose.yaml", "compose.override.yml"}},
		{"COMPOSE_FILE=compose.yaml:compose.prod.yaml\n", []string{"compose.yaml", "compose.prod.yaml"}},
	} {
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(tc.env), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := l.Compose().Config(context.Background(), "app")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(cfg.Files, " ") != strings.Join(tc.want, " ") {
			t.Errorf(".env %q: files = %v, want %v", tc.env, cfg.Files, tc.want)
		}
	}
}
