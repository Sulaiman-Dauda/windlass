package projects

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/agent/fake"
	"github.com/windlass-dev/windlass/internal/policy"
)

func policyKeys(fs []policy.Finding) []string {
	out := []string{}
	for _, f := range fs {
		out = append(out, f.Key)
	}
	return out
}

// Policy reads the allow list from .windlass.json and asks Git about .env
// only for a Git project.
func TestPolicyReadsAllowListAndGit(t *testing.T) {
	ctx := context.Background()
	ag := fake.New()
	ag.Files["app"] = liveFiles()
	ag.Files["app"][manifestFile] = []byte(`{"version":1,"source":"git","git_repo":"https://example.com/acme/app.git",
"git_branch":"main","policy":{"allow":["privileged:web"]}}`)
	ag.Tracked = map[string][]string{"app": {"src/.env", "src/main.go", "src/.env.example"}}
	s, _ := testService(t, ag)
	cfg := agent.ResolvedConfig{WorkingDir: "/srv/app", Services: map[string]agent.ResolvedService{
		"web": {Image: "nginx", Privileged: true, Pid: "host"}}}

	r := s.Policy(ctx, "app", cfg)
	if got := policyKeys(r.Findings); !slices.Equal(got, []string{"host-pid:web", "env-in-git:src/.env"}) {
		t.Errorf("findings = %v", got)
	}
	if got := policyKeys(r.Silenced); !slices.Equal(got, []string{"privileged:web"}) {
		t.Errorf("silenced = %v", got)
	}

	// An upload project is never asked about Git.
	ag.Files["app"][manifestFile] = []byte(`{"version":1,"source":"upload"}`)
	ag.Calls = nil
	r = s.Policy(ctx, "app", cfg)
	if got := policyKeys(r.Findings); !slices.Equal(got, []string{"privileged:web", "host-pid:web"}) {
		t.Errorf("upload findings = %v", got)
	}
	for _, c := range ag.Calls {
		if c == "host.gittracked(app,.env)" {
			t.Error("asked Git about an upload project")
		}
	}
}

// The panel rewrites .windlass.json when domains change; the allow list
// the user wrote must survive that.
func TestSetDomainsKeepsPolicyAllow(t *testing.T) {
	ctx := context.Background()
	s, ag := newStagingFixture(t)
	ag.Files["app"][manifestFile] = []byte(`{"version":1,"source":"upload","policy":{"allow":["docker-socket:proxy"]}}`)
	if err := s.SetDomains(ctx, "app", []DomainConfig{{Hostname: "app.example.com", Service: "web", ContainerPort: 80}}); err != nil {
		t.Fatal(err)
	}
	var m struct {
		Policy struct{ Allow []string } `json:"policy"`
	}
	if err := json.Unmarshal(ag.Files["app"][manifestFile], &m); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Policy.Allow, []string{"docker-socket:proxy"}) {
		t.Errorf("manifest after SetDomains: %s", ag.Files["app"][manifestFile])
	}
}

// The keys scan reads the files Compose loaded, not every compose-looking
// file, and one file it cannot read costs only that file.
func TestPolicyReadsComposeFiles(t *testing.T) {
	ctx := context.Background()
	ag := fake.New()
	key := "KEY: sk_live_" + "aB3dE5fG7hJ9kL2mN4pQ6rS8t\n"
	ag.Files["app"] = map[string][]byte{
		"compose.yaml":     []byte("services: {}\n"),
		"prod.yaml":        []byte(key),
		"compose.old.yaml": []byte(key),
		"huge.yaml":        []byte(key + strings.Repeat("#\n", maxPolicyFile)),
	}
	s, _ := testService(t, ag)
	cfg := agent.ResolvedConfig{WorkingDir: "/srv/app", Services: map[string]agent.ResolvedService{},
		Files: []string{"compose.yaml", "huge.yaml", "/srv/app/prod.yaml", "/etc/other.yaml", "missing.yaml"}}

	r := s.Policy(ctx, "app", cfg)
	if got := policyKeys(r.Findings); !slices.Equal(got, []string{"secret:prod.yaml"}) {
		t.Errorf("findings = %v", got)
	}
	want := []string{"huge.yaml is over 1 MiB, so it was not checked for keys.",
		"A compose file outside the project directory was not checked for keys.",
		"missing.yaml was not found, so it was not checked for keys."}
	if !slices.Equal(r.Notes, want) {
		t.Errorf("notes = %q", r.Notes)
	}
	if ag.Fail = map[string]error{"fs.list": errors.New("disk gone")}; true {
		r = s.Policy(ctx, "app", cfg)
		// The raw error can name host paths; notes reach every role.
		if len(r.Findings) != 0 || len(r.Notes) != 5 || strings.Contains(strings.Join(r.Notes, " "), "disk gone") ||
			r.Notes[0] != "compose.yaml could not be read, so it was not checked for keys." {
			t.Errorf("with reads failing: findings %v, notes %q", policyKeys(r.Findings), r.Notes)
		}
	}
}

// A git ls-files that hangs is cut off and noted; the rest stands.
func TestPolicyGitTimeout(t *testing.T) {
	old := gitTrackedTimeout
	gitTrackedTimeout = 20 * time.Millisecond
	t.Cleanup(func() { gitTrackedTimeout = old })
	ag := fake.New()
	ag.Files["app"] = liveFiles()
	ag.GitTrackedHangs = true
	s, _ := testService(t, ag)
	cfg := agent.ResolvedConfig{Files: []string{"compose.yaml"}, Services: map[string]agent.ResolvedService{"web": {Image: "nginx", Privileged: true}}}
	done := make(chan struct{})
	var r policy.Report
	go func() { r = s.Policy(context.Background(), "app", cfg); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Policy waited on git ls-files")
	}
	if got := policyKeys(r.Findings); !slices.Equal(got, []string{"privileged:web"}) ||
		!slices.Equal(r.Notes, []string{"Git took over 20ms to list its files, so a tracked .env was not looked for."}) {
		t.Errorf("findings %v, notes %q", got, r.Notes)
	}
}

// A failed git ls-files is noted and the other findings stand.
func TestPolicyGitFailure(t *testing.T) {
	ag := fake.New()
	ag.Files["app"] = liveFiles()
	ag.Fail = map[string]error{"host.gittracked": errors.New("fatal: not a git repository: /srv/windlass/app")}
	s, _ := testService(t, ag)
	cfg := agent.ResolvedConfig{Files: []string{"compose.yaml"}, Services: map[string]agent.ResolvedService{"web": {Image: "nginx", Privileged: true}}}
	r := s.Policy(context.Background(), "app", cfg)
	if got := policyKeys(r.Findings); !slices.Equal(got, []string{"privileged:web"}) ||
		!slices.Equal(r.Notes, []string{"Git could not list its files, so a tracked .env was not looked for."}) {
		t.Errorf("findings %v, notes %q", got, r.Notes)
	}
}

// With no compose file named, the keys scan has nothing to read, and the
// report says so rather than look clean.
func TestPolicyNotesNoComposeFiles(t *testing.T) {
	ag := fake.New()
	ag.Files["app"] = liveFiles()
	s, _ := testService(t, ag)
	r := s.Policy(context.Background(), "app", agent.ResolvedConfig{Services: map[string]agent.ResolvedService{}})
	if !slices.Equal(r.Notes, []string{"No compose file was named, so none was checked for keys."}) || !r.Blocking() {
		t.Errorf("notes %q, blocking %v", r.Notes, r.Blocking())
	}
}
