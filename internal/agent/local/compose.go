package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/windlass-dev/windlass/internal/agent"
)

// composeLocal executes Docker Compose through the CLI so behavior is
// identical to what a user gets running the same commands by hand
// (principles 1 and 6). Only --format json outputs are machine-parsed;
// everything else is opaque log text for the UI.
type composeLocal struct{ l *Local }

func (c composeLocal) cmd(ctx context.Context, project string, args ...string) (*exec.Cmd, error) {
	if !agent.ValidProjectName(project) {
		return nil, fmt.Errorf("invalid project name %q", project)
	}
	dir := filepath.Join(c.l.cfg.ProjectsDir, project)
	full := append([]string{"compose", "-p", project}, args...)
	cmd := exec.CommandContext(ctx, c.l.cfg.DockerBin, full...)
	cmd.Dir = dir
	return cmd, nil
}

func (c composeLocal) run(ctx context.Context, project string, out agent.LogSink, args ...string) error {
	cmd, err := c.cmd(ctx, project, args...)
	if err != nil {
		return err
	}
	if err := streamCmd(cmd, out); err != nil {
		return fmt.Errorf("docker compose %s: %w", subcommand(args), err)
	}
	return nil
}

// subcommand finds the Compose command in args, after any -f files, so an
// error names "up" rather than "-f".
func subcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "-f":
			i++
		case !strings.HasPrefix(args[i], "-"):
			return args[i]
		}
	}
	return strings.Join(args, " ")
}

func (c composeLocal) Up(ctx context.Context, req agent.ComposeUpReq, out agent.LogSink) error {
	args, err := c.fileArgs(req.Project, req.ExtraFiles)
	if err != nil {
		return err
	}
	args = append(args, "up", "-d", "--quiet-pull")
	if req.RemoveOrphans {
		args = append(args, "--remove-orphans")
	}
	if req.NoDeps {
		args = append(args, "--no-deps")
	}
	for _, svc := range req.Services {
		if !serviceNameRe.MatchString(svc) {
			return fmt.Errorf("invalid service name %q", svc)
		}
	}
	args = append(args, req.Services...)
	return c.run(ctx, req.Project, out, args...)
}

// serviceNameRe is the Compose specification's service name pattern, with a
// leading letter or digit so a name can never read as a flag.
var serviceNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

func (c composeLocal) ConfigHashes(ctx context.Context, project string, extraFiles []string) (map[string]string, error) {
	args, err := c.fileArgs(project, extraFiles)
	if err != nil {
		return nil, err
	}
	cmd, err := c.cmd(ctx, project, append(args, "config", "--hash", "*")...)
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("compose file invalid: %s", strings.TrimSpace(stderr.String()))
	}
	return parseConfigHashes(stdout.String()), nil
}

func (c composeLocal) UnmatchedHashes(ctx context.Context, project string, extraFiles []string) (map[string]bool, error) {
	out, err := exec.CommandContext(ctx, c.l.cfg.DockerBin, "compose", "version", "--short").Output() //nolint:gosec // G204: the docker binary comes from the panel config and the arguments are fixed
	version := strings.TrimSpace(string(out))
	if err != nil || !envFileHashBug(version) {
		return nil, nil
	}
	args, err := c.fileArgs(project, extraFiles)
	if err != nil {
		return nil, err
	}
	cmd, err := c.cmd(ctx, project, append(args, "config", "--format", "json", "--no-env-resolution")...)
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		// Before v2.35.0 there is no --no-env-resolution, and the resolved
		// config no longer names its env files. Report none, as before.
		if !hasNoEnvResolution(version) {
			return nil, nil
		}
		// From v2.35.0 the flag exists, so a failure is real (an unreadable
		// env file, a timeout). Reporting none would show every env_file
		// service as drifted, so the caller gets the error instead.
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("read env files: %s", msg)
	}
	var cfg struct {
		Services map[string]struct {
			EnvFile []json.RawMessage `json:"env_file"`
		} `json:"services"`
	}
	if err := json.Unmarshal(stdout, &cfg); err != nil {
		return nil, fmt.Errorf("parse compose config: %w", err)
	}
	unmatched := map[string]bool{}
	for name, svc := range cfg.Services {
		if len(svc.EnvFile) > 0 {
			unmatched[name] = true
		}
	}
	return unmatched, nil
}

// envFileHashBug reports whether a `compose version --short` value is in
// the range where `config --hash` leaves env_file out: v2.22.0 up to, not
// including, v5.5.0. A version it cannot read is not.
func envFileHashBug(version string) bool {
	before, ok := composeVersion(version)
	return ok && !before(2, 22) && before(5, 5)
}

// hasNoEnvResolution reports whether a `compose version --short` value has
// `config --no-env-resolution`, which came in v2.35.0. A version it cannot
// read has not.
func hasNoEnvResolution(version string) bool {
	before, ok := composeVersion(version)
	return ok && !before(2, 35)
}

// composeVersion reads the major and minor of a `compose version --short`
// value and returns a test for "older than major.minor".
func composeVersion(version string) (before func(major, minor int) bool, ok bool) {
	version = strings.TrimPrefix(version, "v")
	if i := strings.IndexAny(version, "-+"); i >= 0 {
		version = version[:i]
	}
	parts := strings.Split(version, ".")
	if len(parts) < 2 {
		return nil, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return nil, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, false
	}
	return func(m, n int) bool { return major < m || major == m && minor < n }, true
}

// parseConfigHashes reads `compose config --hash` output: one line per
// service, the name then the hash.
func parseConfigHashes(out string) map[string]string {
	hashes := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if fields := strings.Fields(line); len(fields) == 2 {
			hashes[fields[0]] = fields[1]
		}
	}
	return hashes
}

// fileArgs is the -f list for a command that layers extraFiles over the
// project's own files. With none it is empty, and Compose finds the files
// itself.
func (c composeLocal) fileArgs(project string, extraFiles []string) ([]string, error) {
	if len(extraFiles) == 0 {
		return nil, nil
	}
	if !agent.ValidProjectName(project) {
		return nil, fmt.Errorf("invalid project name %q", project)
	}
	args := []string{}
	// Naming any file with -f stops Compose finding the project's own
	// and its override file, so name those first.
	for _, f := range projectComposeFiles(filepath.Join(c.l.cfg.ProjectsDir, project)) {
		args = append(args, "-f", f)
	}
	for _, f := range extraFiles {
		// Compose resolves -f relative to the project directory; reject
		// anything that could escape it.
		if strings.ContainsAny(f, "/\\") || strings.HasPrefix(f, ".") {
			return nil, fmt.Errorf("invalid extra compose file %q", f)
		}
		args = append(args, "-f", f)
	}
	return args, nil
}

func (c composeLocal) Create(ctx context.Context, project string, out agent.LogSink) error {
	return c.run(ctx, project, out, "create", "--quiet-pull")
}

// projectComposeFiles names the files Compose loads in dir when none is
// given: those COMPOSE_FILE lists, or else the project file, compose.yaml
// or compose.yml (the two names projects are discovered by), then the first
// override file that exists, in Compose's own order of preference.
func projectComposeFiles(dir string) []string {
	if files := composeFileSetting(dir); len(files) > 0 {
		return files
	}
	files := []string{"compose.yaml"}
	if _, err := os.Stat(filepath.Join(dir, "compose.yaml")); err != nil {
		if _, err := os.Stat(filepath.Join(dir, "compose.yml")); err == nil {
			files[0] = "compose.yml"
		}
	}
	for _, name := range []string{"compose.override.yml", "compose.override.yaml",
		"docker-compose.override.yml", "docker-compose.override.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return append(files, name)
		}
	}
	return files
}

// composeFileSetting splits COMPOSE_FILE as Compose reads it: from the
// environment first, then from the project's .env, on
// COMPOSE_PATH_SEPARATOR or ":".
func composeFileSetting(dir string) []string {
	env := map[string]string{}
	if data, err := os.ReadFile(filepath.Join(dir, ".env")); err == nil { //nolint:gosec // G304: the project's own .env
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
			key, value, ok := strings.Cut(line, "=")
			key = strings.TrimSpace(key)
			if !ok || (key != "COMPOSE_FILE" && key != "COMPOSE_PATH_SEPARATOR") {
				continue
			}
			value = strings.TrimSpace(value)
			if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
				value = value[1 : len(value)-1]
			}
			env[key] = value
		}
	}
	for _, key := range []string{"COMPOSE_FILE", "COMPOSE_PATH_SEPARATOR"} {
		if v, ok := os.LookupEnv(key); ok {
			env[key] = v
		}
	}
	sep := env["COMPOSE_PATH_SEPARATOR"]
	if sep == "" {
		sep = string(os.PathListSeparator)
	}
	var files []string
	for _, f := range strings.Split(env["COMPOSE_FILE"], sep) {
		if f = strings.TrimSpace(f); f != "" {
			files = append(files, f)
		}
	}
	return files
}

func (c composeLocal) Down(ctx context.Context, project string, removeVolumes bool, out agent.LogSink) error {
	args := []string{"down"}
	if removeVolumes {
		args = append(args, "--volumes")
	}
	return c.run(ctx, project, out, args...)
}

func (c composeLocal) Stop(ctx context.Context, project string, out agent.LogSink) error {
	return c.run(ctx, project, out, "stop")
}

func (c composeLocal) Restart(ctx context.Context, project string, out agent.LogSink) error {
	return c.run(ctx, project, out, "restart")
}

func (c composeLocal) Pull(ctx context.Context, project string, out agent.LogSink) error {
	// --ignore-buildable: services built locally have nothing to pull.
	return c.run(ctx, project, out, "pull", "--ignore-buildable")
}

func (c composeLocal) Build(ctx context.Context, project string, out agent.LogSink) error {
	return c.run(ctx, project, out, "build")
}

// composePS matches `docker compose ps --format json` (one JSON object per
// line since compose v2.21).
type composePS struct {
	Service    string `json:"Service"`
	Name       string `json:"Name"`
	State      string `json:"State"`
	Health     string `json:"Health"`
	ExitCode   int    `json:"ExitCode"`
	Image      string `json:"Image"`
	Publishers []struct {
		PublishedPort int    `json:"PublishedPort"`
		TargetPort    int    `json:"TargetPort"`
		Protocol      string `json:"Protocol"`
	} `json:"Publishers"`
}

func (c composeLocal) PS(ctx context.Context, project string) ([]agent.ServiceStatus, error) {
	cmd, err := c.cmd(ctx, project, "ps", "-a", "--format", "json")
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker compose ps: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	var out []agent.ServiceStatus
	dec := json.NewDecoder(&stdout)
	for dec.More() {
		var row composePS
		if err := dec.Decode(&row); err != nil {
			return nil, fmt.Errorf("parse compose ps output: %w", err)
		}
		s := agent.ServiceStatus{
			Service:  row.Service,
			Name:     row.Name,
			State:    row.State,
			Health:   row.Health,
			ExitCode: row.ExitCode,
			Image:    row.Image,
		}
		for _, p := range row.Publishers {
			if p.PublishedPort > 0 {
				s.PublishedPorts = append(s.PublishedPorts, agent.PortBinding{
					HostPort:      p.PublishedPort,
					ContainerPort: p.TargetPort,
					Protocol:      p.Protocol,
				})
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// composeConfig matches the subset of `docker compose config --format json`
// Windlass needs.
type composeConfig struct {
	Services map[string]composeService `json:"services"`
	Volumes  map[string]struct {
		Name     string `json:"name"`
		External bool   `json:"external"`
	} `json:"volumes"`
	Networks map[string]struct {
		Name     string `json:"name"`
		External bool   `json:"external"`
	} `json:"networks"`
}

type composeService struct {
	Image  string          `json:"image"`
	Build  json.RawMessage `json:"build"`
	Expose []string        `json:"expose"`
	Ports  []struct {
		Target    int    `json:"target"`
		Published string `json:"published"`
		HostIP    string `json:"host_ip"`
	} `json:"ports"`
	ContainerName string                     `json:"container_name"`
	NetworkMode   string                     `json:"network_mode"`
	Networks      map[string]json.RawMessage `json:"networks"`
	Volumes       []struct {
		Type     string `json:"type"`
		Source   string `json:"source"`
		Target   string `json:"target"`
		ReadOnly bool   `json:"read_only"`
	} `json:"volumes"`
	Labels map[string]string `json:"labels"`
	// Environment has env_file contents folded in by compose config. A key
	// without a value is null.
	Environment map[string]*string `json:"environment"`
	MemLimit    byteValue          `json:"mem_limit"`
	CPUs        numberValue        `json:"cpus"`
	Deploy      struct {
		Resources struct {
			Limits struct {
				Memory byteValue   `json:"memory"`
				CPUs   numberValue `json:"cpus"`
			} `json:"limits"`
		} `json:"resources"`
	} `json:"deploy"`
}

// limits reports what Compose applies to the container. It honours
// deploy.resources.limits outside Swarm as well as mem_limit and cpus, and
// refuses a file that sets both to different values.
func (s composeService) limits() (memory int64, cpus float64) {
	memory, cpus = int64(s.MemLimit), float64(s.CPUs)
	if memory == 0 {
		memory = int64(s.Deploy.Resources.Limits.Memory)
	}
	if cpus == 0 {
		cpus = float64(s.Deploy.Resources.Limits.CPUs)
	}
	return memory, cpus
}

// Compose versions have emitted resource numbers as both JSON numbers and
// strings. Accept both so a valid compose file never fails panel parsing.
type numberValue float64

func (n *numberValue) UnmarshalJSON(data []byte) error {
	var value float64
	if len(data) > 0 && data[0] == '"' {
		parsed, err := strconv.ParseFloat(strings.Trim(string(data), `"`), 64)
		if err != nil {
			return err
		}
		value = parsed
	} else if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*n = numberValue(value)
	return nil
}

// Compose emits mem_limit as a quoted byte count rather than a number, so it
// needs the same tolerance as cpus. Without it every compose file that sets a
// memory limit fails to parse and the deployment stops.
type byteValue int64

func (b *byteValue) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		text := strings.Trim(string(data), `"`)
		if text == "" {
			*b = 0
			return nil
		}
		parsed, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return err
		}
		*b = byteValue(parsed)
		return nil
	}
	var value int64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*b = byteValue(value)
	return nil
}

func (c composeLocal) Config(ctx context.Context, project string) (agent.ResolvedConfig, error) {
	cmd, err := c.cmd(ctx, project, "config", "--format", "json")
	if err != nil {
		return agent.ResolvedConfig{}, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// compose config failing means the file is invalid, surface its
		// message, which is the useful part.
		return agent.ResolvedConfig{}, fmt.Errorf("compose file invalid: %s", strings.TrimSpace(stderr.String()))
	}

	var cfg composeConfig
	if err := json.Unmarshal(stdout.Bytes(), &cfg); err != nil {
		return agent.ResolvedConfig{}, fmt.Errorf("parse compose config: %w", err)
	}
	resolved := agent.ResolvedConfig{
		Services:   map[string]agent.ResolvedService{},
		Volumes:    map[string]agent.ResolvedVolume{},
		Networks:   map[string]agent.ResolvedNetwork{},
		WorkingDir: filepath.Join(c.l.cfg.ProjectsDir, project),
		Files:      projectComposeFiles(filepath.Join(c.l.cfg.ProjectsDir, project)),
	}
	for key, v := range cfg.Volumes {
		resolved.Volumes[key] = agent.ResolvedVolume{Name: v.Name, External: v.External}
	}
	policyFields, internal := readHostAccess(stdout.Bytes())
	for key, n := range cfg.Networks {
		resolved.Networks[key] = agent.ResolvedNetwork{Name: n.Name, External: n.External, Internal: internal[key]}
	}
	for name, svc := range cfg.Services {
		ports := make([]int, 0, len(svc.Expose)+len(svc.Ports))
		for _, exposed := range svc.Expose {
			if port, err := strconv.Atoi(strings.SplitN(exposed, "/", 2)[0]); err == nil {
				ports = append(ports, port)
			}
		}
		for _, published := range svc.Ports {
			ports = append(ports, published.Target)
		}
		memory, cpus := svc.limits()
		rs := agent.ResolvedService{
			Image: svc.Image, ContainerPorts: ports, MemoryLimit: memory, CPULimit: cpus,
			Build:         len(svc.Build) > 0 && string(svc.Build) != "null",
			ContainerName: svc.ContainerName, NetworkMode: svc.NetworkMode,
		}
		for _, p := range svc.Ports {
			if p.Published != "" {
				rs.PublishedPorts = append(rs.PublishedPorts,
					agent.PublishedPort{HostIP: p.HostIP, Published: p.Published, Target: p.Target})
			}
		}
		for key := range svc.Networks {
			rs.Networks = append(rs.Networks, key)
		}
		sort.Strings(rs.Networks)
		for _, v := range svc.Volumes {
			rs.Mounts = append(rs.Mounts, agent.Mount{Type: v.Type, Source: v.Source,
				Target: v.Target, ReadOnly: v.ReadOnly})
		}
		for key, value := range svc.Environment {
			if value != nil {
				if rs.Environment == nil {
					rs.Environment = map[string]string{}
				}
				rs.Environment[key] = *value
			}
		}
		hostAccess(&rs, policyFields[name], svc.Build)
		for _, p := range svc.Ports {
			if p.Published == "" {
				rs.RandomPorts = append(rs.RandomPorts, agent.PublishedPort{HostIP: p.HostIP, Target: p.Target})
			}
		}
		resolved.Services[name] = rs
		if rawURL := strings.TrimSpace(svc.Labels["windlass.health.url"]); rawURL != "" {
			check := agent.ApplicationHealthCheck{Service: name, URL: rawURL,
				ExpectedStatus: 200, StabilitySeconds: 10}
			if value, err := strconv.Atoi(svc.Labels["windlass.health.status"]); err == nil && value > 0 {
				check.ExpectedStatus = value
			}
			if value, err := strconv.Atoi(svc.Labels["windlass.health.stability_seconds"]); err == nil && value >= 0 {
				check.StabilitySeconds = value
			}
			check.Contains = svc.Labels["windlass.health.contains"]
			resolved.HealthChecks = append(resolved.HealthChecks, check)
		}
	}
	return resolved, nil
}
