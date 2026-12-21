package policy

import (
	"slices"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
)

const projectDir = "/srv/windlass/projects/app"

// keyBody makes n characters a key could hold, varied enough to pass the
// placeholder check. Test keys are built at run time so no whole key is
// written in the source for a secret scanner to trip on.
func keyBody(n int) string {
	const alphabet = "aB3dE5fG7hJ9kL2mN4pQ6rS8tU0vW1xYz"
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteByte(alphabet[i%len(alphabet)])
	}
	return b.String()
}

func digits(n int) string { return strings.Repeat("1234567890", 2)[:n] }

func hexBody(n int) string { return strings.Repeat("0123456789abcdef", 3)[:n] }

func upperBody(n int) string { return strings.Repeat("Q7W3E9R2T5Y8U1I4O6P0", 2)[:n] }

func one(svc agent.ResolvedService) agent.ResolvedConfig {
	return agent.ResolvedConfig{WorkingDir: projectDir,
		Services: map[string]agent.ResolvedService{"web": svc},
		Networks: map[string]agent.ResolvedNetwork{"default": {Name: "app_default"},
			"private": {Name: "app_private", Internal: true}}}
}

func keys(findings []Finding) []string {
	out := []string{}
	for _, f := range findings {
		out = append(out, f.Key)
	}
	return out
}

// Each rule warns on the setting it names and stays quiet on the ordinary
// settings beside it.
func TestCheckRules(t *testing.T) {
	bind := func(source string, ro bool) agent.Mount {
		return agent.Mount{Type: "bind", Source: source, Target: "/data", ReadOnly: ro}
	}
	cases := []struct {
		name string
		svc  agent.ResolvedService
		want []string
	}{
		{"plain service", agent.ResolvedService{Image: "nginx"}, []string{}},
		{"privileged", agent.ResolvedService{Image: "nginx", Privileged: true}, []string{"privileged:web"}},
		{"network host", agent.ResolvedService{Image: "nginx", NetworkMode: "host"}, []string{"host-network:web"}},
		{"network of another container", agent.ResolvedService{Image: "nginx", NetworkMode: "container:vpn"}, []string{}},
		{"pid host", agent.ResolvedService{Image: "nginx", Pid: "host"}, []string{"host-pid:web"}},
		{"pid of another service", agent.ResolvedService{Image: "nginx", Pid: "service:app"}, []string{}},
		{"ipc host", agent.ResolvedService{Image: "nginx", Ipc: "host"}, []string{"host-ipc:web"}},
		{"ipc shareable", agent.ResolvedService{Image: "nginx", Ipc: "shareable"}, []string{}},
		{"userns host", agent.ResolvedService{Image: "nginx", UsernsMode: "host"}, []string{"host-userns:web"}},
		{"cap_add risky", agent.ResolvedService{Image: "nginx", CapAdd: []string{"SYS_ADMIN"}}, []string{"cap-add:web"}},
		{"cap_add with CAP_ prefix", agent.ResolvedService{Image: "nginx", CapAdd: []string{"CAP_NET_ADMIN"}}, []string{"cap-add:web"}},
		{"cap_add all, lower case", agent.ResolvedService{Image: "nginx", CapAdd: []string{"all"}}, []string{"cap-add:web"}},
		{"cap_add ordinary", agent.ResolvedService{Image: "nginx", CapAdd: []string{"NET_BIND_SERVICE", "CHOWN"}}, []string{}},
		{"devices", agent.ResolvedService{Image: "nginx", Devices: []string{"/dev/fuse"}}, []string{"devices:web"}},
		{"bind outside, writable", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{bind("/srv/media", false)}},
			[]string{"host-path:web"}},
		{"bind of the time zone, read-only", agent.ResolvedService{Image: "nginx",
			Mounts: []agent.Mount{bind("/etc/localtime", true), bind("/etc/ssl/certs/", true)}}, []string{}},
		{"files under the harmless paths, read-only", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{
			bind("/etc/ssl/certs/ca-certificates.crt", true), bind("/usr/share/zoneinfo/Europe/London", true),
			bind("/etc/machine-id", true), bind("/etc/pki/ca-trust/extracted", true)}}, []string{}},
		{"near the harmless paths", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{bind("/etc/ssl/private", true)}},
			[]string{"host-path:web"}},
		{"/proc, read-only", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{bind("/proc", true)}},
			[]string{"host-path:web"}},
		{"/etc/letsencrypt, read-only", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{bind("/etc/letsencrypt", true)}},
			[]string{"host-path:web"}},
		{"certificates, writable", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{bind("/etc/ssl/certs/ca.crt", false)}},
			[]string{"host-path:web"}},
		{"bind outside, read-only", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{bind("/srv/media", true)}},
			[]string{"host-path:web"}},
		{"time zone file, writable", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{bind("/etc/localtime", false)}},
			[]string{"host-path:web"}},
		{"host root, read-only", agent.ResolvedService{Image: "alpine", Mounts: []agent.Mount{bind("/", true)}},
			[]string{"docker-socket:web"}},
		{"/var/run, read-only", agent.ResolvedService{Image: "alpine", Mounts: []agent.Mount{bind("/var/run", true)}},
			[]string{"docker-socket:web"}},
		{"/run", agent.ResolvedService{Image: "alpine", Mounts: []agent.Mount{bind("/run/", false)}},
			[]string{"docker-socket:web"}},
		{"/var/lib, beside the socket", agent.ResolvedService{Image: "alpine", Mounts: []agent.Mount{bind("/var/lib/app", true)}},
			[]string{"host-path:web"}},
		{"bind inside the project", agent.ResolvedService{Image: "nginx", Mounts: []agent.Mount{bind(projectDir+"/data", false)}},
			[]string{}},
		{"bind of a sibling with the same prefix", agent.ResolvedService{Image: "nginx",
			Mounts: []agent.Mount{bind(projectDir+"-old/data", false)}}, []string{"host-path:web"}},
		{"named volume", agent.ResolvedService{Image: "nginx",
			Mounts: []agent.Mount{{Type: "volume", Source: "data", Target: "/data"}, {Type: "tmpfs", Target: "/tmp"}}}, []string{}},
		{"docker socket, read-only too", agent.ResolvedService{Image: "traefik",
			Mounts: []agent.Mount{bind("/var/run/docker.sock", true)}}, []string{"docker-socket:web"}},
		{"podman socket", agent.ResolvedService{Image: "traefik",
			Mounts: []agent.Mount{bind("/run/user/1000/podman/podman.sock", false)}}, []string{"docker-socket:web"}},
		{"seccomp unconfined", agent.ResolvedService{Image: "nginx", SecurityOpt: []string{"seccomp:unconfined"}},
			[]string{"unconfined:web"}},
		{"apparmor unconfined with =", agent.ResolvedService{Image: "nginx", SecurityOpt: []string{"apparmor=unconfined"}},
			[]string{"unconfined:web"}},
		{"ordinary security_opt", agent.ResolvedService{Image: "nginx",
			SecurityOpt: []string{"no-new-privileges:true", "seccomp=/etc/profile.json"}}, []string{}},
		{"database port on every interface", agent.ResolvedService{Image: "postgres:16", Networks: []string{"private"},
			PublishedPorts: []agent.PublishedPort{{Published: "5432", Target: 5432}}}, []string{"database-port:web"}},
		{"database port on 0.0.0.0", agent.ResolvedService{Image: "docker.io/library/mysql:8", Networks: []string{"private"},
			PublishedPorts: []agent.PublishedPort{{HostIP: "0.0.0.0", Published: "3306", Target: 3306}}}, []string{"database-port:web"}},
		{"database port on ::", agent.ResolvedService{Image: "redis:7", Networks: []string{"private"},
			PublishedPorts: []agent.PublishedPort{{HostIP: "::", Published: "6379", Target: 6379}}}, []string{"database-port:web"}},
		{"database on a random host port", agent.ResolvedService{Image: "mongo", Networks: []string{"private"},
			RandomPorts: []agent.PublishedPort{{Target: 27017}}}, []string{"database-port:web"}},
		{"database port on loopback", agent.ResolvedService{Image: "mariadb:11", Networks: []string{"private"},
			PublishedPorts: []agent.PublishedPort{{HostIP: "127.0.0.1", Published: "3306", Target: 3306}},
			RandomPorts:    []agent.PublishedPort{{HostIP: "::1", Target: 3306}}}, []string{}},
		{"web port on every interface", agent.ResolvedService{Image: "nginx",
			PublishedPorts: []agent.PublishedPort{{Published: "80", Target: 80}}}, []string{}},
		{"exporter beside a database", agent.ResolvedService{Image: "prometheuscommunity/postgres-exporter",
			PublishedPorts: []agent.PublishedPort{{Published: "9187", Target: 9187}}}, []string{}},
		{"database on the default network", agent.ResolvedService{Image: "postgres:16"}, []string{"egress:web"}},
		{"database on an internal and an open network", agent.ResolvedService{Image: "postgres:16",
			Networks: []string{"default", "private"}}, []string{"egress:web"}},
		{"database on an internal network", agent.ResolvedService{Image: "postgres:16", Networks: []string{"private"}}, []string{}},
		{"database with no network", agent.ResolvedService{Image: "postgres:16", NetworkMode: "none"}, []string{}},
		{"build arg secret", agent.ResolvedService{Image: "app", Build: true,
			BuildArgs: map[string]string{"NPM_TOKEN": "ghp_" + keyBody(36), "NODE_ENV": "production"}}, []string{"secret:web"}},
		{"ordinary build args", agent.ResolvedService{Image: "app", Build: true,
			BuildArgs: map[string]string{"NODE_ENV": "production", "VERSION": "1.2.3"}}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := keys(Check(one(tc.svc), nil))
			if !slices.Equal(got, tc.want) {
				t.Errorf("findings = %v, want %v", got, tc.want)
			}
		})
	}
}

// The egress hint is a suggestion; everything else is a warning.
func TestLevels(t *testing.T) {
	findings := Check(one(agent.ResolvedService{Image: "postgres", Privileged: true}), nil)
	for _, f := range findings {
		want := Warning
		if f.Rule == RuleEgress {
			want = Suggestion
		}
		if f.Level != want {
			t.Errorf("%s is %s, want %s", f.Key, f.Level, want)
		}
	}
	if len(findings) != 2 {
		t.Errorf("findings = %v", keys(findings))
	}
}

// A key written into a compose file is found by its prefix and real length,
// and the finding names the prefix and length only.
func TestSecretsInComposeFile(t *testing.T) {
	keysByKind := map[string]string{
		"AWS":                 "AKIA" + upperBody(16),
		"AWS temporary":       "ASIA" + upperBody(16),
		"Slack app":           "xapp-1-A" + upperBody(10) + "-" + digits(13) + "-" + hexBody(32) + hexBody(32),
		"Stripe as a default": "${STRIPE_KEY:-sk_live_" + keyBody(24) + "}",
		"GitHub as a default": "${TOKEN-ghp_" + keyBody(36) + "}",
		"AWS as an error":     "${KEY:?AKIA" + upperBody(16) + "}",
		"GitHub classic":      "ghp_" + keyBody(36),
		"GitHub app":          "ghs_" + keyBody(36),
		"GitHub fine":         "github_pat_" + keyBody(22) + "_" + keyBody(59),
		"Slack bot":           "xoxb-" + digits(12) + "-" + digits(13) + "-" + keyBody(24),
		"Slack user":          "xoxp-" + digits(11) + "-" + digits(11) + "-" + digits(12) + "-" + hexBody(32),
		"Stripe":              "sk_live_" + keyBody(24),
		"Stripe restricted":   "rk_live_" + keyBody(99),
		"OpenAI legacy":       "sk-" + keyBody(20) + "T3BlbkFJ" + keyBody(20),
		"OpenAI project":      "sk-proj-" + keyBody(74) + "T3BlbkFJ" + keyBody(74),
		"Anthropic":           "sk-ant-api03-" + keyBody(93) + "AA",
		"Anthropic admin":     "sk-ant-admin01-" + keyBody(93) + "AA",
	}
	for kind, key := range keysByKind {
		t.Run(kind, func(t *testing.T) {
			file := "services:\n  web:\n    image: app\n    environment:\n      KEY: \"" + key + "\"\n"
			findings := Check(agent.ResolvedConfig{WorkingDir: projectDir}, []File{{Name: "compose.yaml", Data: []byte(file)}})
			if len(findings) != 1 {
				t.Fatalf("findings = %v, want one", findings)
			}
			f := findings[0]
			if f.Key != "secret:compose.yaml" || f.Service != "" || !strings.Contains(f.Message, "compose.yaml line 5") {
				t.Errorf("finding = %+v", f)
			}
			// The message may hold the prefix, never the random part.
			if strings.Contains(f.Message, key[len(key)-12:]) {
				t.Errorf("message shows the key: %s", f.Message)
			}
		})
	}
}

// Ordinary compose files hold nothing that looks like a key.
func TestNoSecretInOrdinaryFiles(t *testing.T) {
	for name, text := range map[string]string{
		"interpolated":             "      GITHUB_TOKEN: ${GITHUB_TOKEN}\n      AWS_ACCESS_KEY_ID: ${AWS_ACCESS_KEY_ID:?set it}",
		"AWS documentation":        "      AWS_ACCESS_KEY_ID: AKIAIOSFODNN7EXAMPLE",
		"dash inside a word":       "      ID: my-ghp_" + keyBody(36),
		"default of a longer word": "      ID: ${X:-abc-sk_live_" + keyBody(24) + "}",
		"too short":                "      TOKEN: ghp_" + keyBody(20),
		"too long":                 "      TOKEN: ghp_" + keyBody(40),
		"inside a longer word":     "      ID: xAKIA" + upperBody(16),
		"placeholder":              "      STRIPE_KEY: sk_live_" + strings.Repeat("x", 24),
		"test key":                 "      STRIPE_KEY: sk_test_" + keyBody(24),
		"no OpenAI marker":         "      KEY: sk-" + keyBody(48),
		"digest":                   "    image: nginx@sha256:" + hexBody(48) + hexBody(16),
		"Slack webhook path":       "      HOOK: https://hooks.slack.com/services/T000/B000/" + keyBody(24),
	} {
		t.Run(name, func(t *testing.T) {
			got := Check(agent.ResolvedConfig{}, []File{{Name: "compose.yaml", Data: []byte(text)}})
			if len(got) != 0 {
				t.Errorf("findings = %v", got)
			}
		})
	}
}

func TestTrackedEnv(t *testing.T) {
	got := TrackedEnv([]string{"src/config/.env", "src/.env"})
	if !slices.Equal(keys(got), []string{"env-in-git:src/.env", "env-in-git:src/config/.env"}) || !strings.HasPrefix(got[0].Message, "src/.env ") {
		t.Errorf("findings = %+v", got)
	}
	if got := TrackedEnv(nil); len(got) != 0 {
		t.Errorf("no tracked files gave %v", got)
	}
}

// An allow entry silences one service's finding by key, or a rule for
// every service; anything else stands.
func TestApply(t *testing.T) {
	cfg := agent.ResolvedConfig{WorkingDir: projectDir, Services: map[string]agent.ResolvedService{
		"web":    {Image: "nginx", Privileged: true, Pid: "host"},
		"worker": {Image: "app", Privileged: true},
	}}
	findings := Check(cfg, nil)
	r := Apply(findings, []string{" Privileged:Web ", "nonsense"})
	if !slices.Equal(keys(r.Silenced), []string{"privileged:web"}) ||
		!slices.Equal(keys(r.Findings), []string{"host-pid:web", "privileged:worker"}) {
		t.Errorf("by key: findings %v, silenced %v", keys(r.Findings), keys(r.Silenced))
	}
	if !r.Blocking() {
		t.Error("warnings stand, so a refusing check would refuse")
	}
	r = Apply(findings, []string{"privileged", "host-pid:web"})
	if len(r.Findings) != 0 || len(r.Silenced) != 3 {
		t.Errorf("by rule: findings %v, silenced %v", keys(r.Findings), keys(r.Silenced))
	}
	if r.Blocking() {
		t.Error("everything is silenced, so nothing blocks")
	}
	suggestion := Apply(Check(one(agent.ResolvedService{Image: "postgres"}), nil), nil)
	if len(suggestion.Findings) != 1 || suggestion.Blocking() {
		t.Errorf("a suggestion alone must not block: %+v", suggestion)
	}
}

// A file's secret has its own key, so allowing it leaves the other files
// and the build args reported.
// A check that could not read a file cannot call the project clean, so
// it blocks a caller that refuses on findings, as previews will.
func TestBlockingWhenIncomplete(t *testing.T) {
	r := Apply(nil, nil)
	if r.Blocking() {
		t.Error("an empty, complete report blocks")
	}
	r.Notes = []string{"compose.yaml could not be read, so it was not checked for keys."}
	if !r.Blocking() {
		t.Error("a report with notes does not block")
	}
}

func TestApplyFileSecretKey(t *testing.T) {
	cfg := one(agent.ResolvedService{Image: "app", Build: true, Networks: []string{"private"},
		BuildArgs: map[string]string{"TOKEN": "ghp_" + keyBody(36)}})
	line := []byte("      KEY: sk_live_" + keyBody(24) + "\n")
	findings := Check(cfg, []File{{Name: "compose.yaml", Data: line}, {Name: "compose.override.yaml", Data: line}})
	r := Apply(findings, []string{"secret:compose.yaml"})
	if !slices.Equal(keys(r.Silenced), []string{"secret:compose.yaml"}) ||
		!slices.Equal(keys(r.Findings), []string{"secret:web", "secret:compose.override.yaml"}) {
		t.Errorf("findings %v, silenced %v", keys(r.Findings), keys(r.Silenced))
	}
}
