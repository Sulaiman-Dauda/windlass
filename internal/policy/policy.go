// Package policy reads a resolved compose file for settings that give a
// project more of the host than it needs: privileged containers, host
// namespaces, extra capabilities, host paths, the Docker socket, open
// database ports and secrets written into the file. Every finding is
// advice. Nothing here stops a deploy; the compose file stays the authority,
// and a finding the owner accepts is silenced in .windlass.json.
//
// The package has no Docker and no I/O: callers hand it what the agent read.
package policy

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/dbdetect"
)

// Level says how a finding is shown.
type Level string

const (
	// Warning is a setting that gives the project the host, or a secret
	// where it should not be.
	Warning Level = "warning"
	// Suggestion is hardening worth considering. It is never shown in a
	// warning colour.
	Suggestion Level = "suggestion"
)

// Rules, as named in a finding and in .windlass.json's policy.allow.
const (
	RulePrivileged   = "privileged"
	RuleHostNetwork  = "host-network"
	RuleHostPID      = "host-pid"
	RuleHostIPC      = "host-ipc"
	RuleHostUserns   = "host-userns"
	RuleCapAdd       = "cap-add"
	RuleDevices      = "devices"
	RuleHostPath     = "host-path"
	RuleDockerSocket = "docker-socket"
	RuleUnconfined   = "unconfined"
	RuleDatabasePort = "database-port"
	RuleSecret       = "secret"
	RuleEnvInGit     = "env-in-git"
	RuleEgress       = "egress"
)

// Finding is one thing the check noticed.
type Finding struct {
	// Service is empty for a finding about a file rather than a service.
	Service string `json:"service,omitempty"`
	Rule    string `json:"rule"`
	Level   Level  `json:"level"`
	// Message reads after the service name: "web runs privileged, ...".
	Message string `json:"message"`
	// Key is the policy.allow entry that silences this finding alone:
	// "rule:service", or for a finding about a file "rule:path", the
	// compose file holding a key or the tracked .env.
	Key string `json:"key"`
}

// Line is the finding as one sentence, service first.
func (f Finding) Line() string {
	if f.Service == "" {
		return f.Message
	}
	return f.Service + " " + f.Message
}

// File is one compose file as written, before interpolation.
type File struct {
	Name string
	Data []byte
}

// Report is the check's answer for a project.
type Report struct {
	Findings []Finding `json:"findings"`
	// Silenced are the findings .windlass.json's policy.allow names.
	Silenced []Finding `json:"silenced"`
	// Notes say what the check could not read, so a partial answer is
	// not mistaken for a clean one.
	Notes []string `json:"notes"`
}

// Blocking reports whether a check that refuses on findings would refuse:
// any warning that is not silenced, or any note, since a check that could
// not read a file cannot say the project is clean. Deploys never ask; it is
// there for callers that will, such as preview environments, which run
// code from forks and must fail closed.
func (r Report) Blocking() bool {
	if len(r.Notes) > 0 {
		return true
	}
	for _, f := range r.Findings {
		if f.Level == Warning {
			return true
		}
	}
	return false
}

// riskyCaps are the capabilities that reach past the container. Others,
// such as NET_BIND_SERVICE or CHOWN, are left alone.
var riskyCaps = map[string]bool{
	"ALL": true, "SYS_ADMIN": true, "NET_ADMIN": true, "SYS_PTRACE": true,
	"SYS_MODULE": true, "DAC_READ_SEARCH": true,
}

// Check reads cfg, the resolved compose model, and files, the compose files
// as written, and returns its findings sorted by service and rule. Secrets
// are looked for in the files rather than in cfg, because a value that
// reaches cfg through ${VAR} lives in .env, which is where it belongs. Build
// args are the exception: whatever their source, they stay in the image.
func Check(cfg agent.ResolvedConfig, files []File) []Finding {
	var out []Finding
	add := func(service, rule string, level Level, format string, args ...any) {
		key := rule
		if service != "" {
			key = rule + ":" + service
		}
		out = append(out, Finding{Service: service, Rule: rule, Level: level,
			Message: fmt.Sprintf(format, args...), Key: key})
	}
	names := make([]string, 0, len(cfg.Services))
	for name := range cfg.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		svc := cfg.Services[name]
		if svc.Privileged {
			add(name, RulePrivileged, Warning,
				"runs privileged, with every device and capability, so it is root on the host")
		}
		if svc.NetworkMode == "host" {
			add(name, RuleHostNetwork, Warning,
				"uses network_mode: host, so it can reach everything listening on the server's loopback, the Docker socket proxy included")
		}
		if svc.Pid == "host" {
			add(name, RuleHostPID, Warning, "uses pid: host, so it can see and signal every process on the server")
		}
		if svc.Ipc == "host" {
			add(name, RuleHostIPC, Warning, "uses ipc: host, so it shares the server's shared memory with every process")
		}
		if svc.UsernsMode == "host" {
			add(name, RuleHostUserns, Warning,
				"uses userns_mode: host, so root in the container is root on the host even where Docker remaps users")
		}
		if caps := addedCaps(svc.CapAdd); len(caps) > 0 {
			noun, verb := "capability", "reaches"
			if len(caps) > 1 {
				noun, verb = "capabilities", "reach"
			}
			add(name, RuleCapAdd, Warning, "adds the %s %s, which %s past the container into the host's kernel",
				noun, strings.Join(caps, ", "), verb)
		}
		if len(svc.Devices) > 0 {
			add(name, RuleDevices, Warning, "is given the host's %s", strings.Join(svc.Devices, ", "))
		}
		for _, m := range svc.Mounts {
			switch {
			case m.Type == "bind" && dockerSocket(m.Source):
				add(name, RuleDockerSocket, Warning,
					"mounts the Docker socket %s, which controls every container on the server and so the server itself. Read-only does not limit that",
					m.Source)
			case m.Type == "bind" && holdsDockerSocket(m.Source):
				add(name, RuleDockerSocket, Warning,
					"mounts %s, which holds the Docker socket, and that socket controls every container on the server and so the server itself. Read-only does not limit that",
					m.Source)
			case !cfg.HostBind(m) || harmlessReadOnly(m):
			case m.ReadOnly:
				add(name, RuleHostPath, Warning,
					"can read %s on the host, outside the project directory. It is mounted read-only, so it cannot change it", m.Source)
			default:
				add(name, RuleHostPath, Warning,
					"can write to %s on the host, outside the project directory", m.Source)
			}
		}
		if opts := unconfined(svc.SecurityOpt); len(opts) > 0 {
			add(name, RuleUnconfined, Warning, "turns off a kernel safeguard with security_opt %s",
				strings.Join(opts, ", "))
		}
		if isDatabase(svc.Image) {
			for _, p := range openPorts(svc) {
				add(name, RuleDatabasePort, Warning,
					"publishes database port %s on every interface, so anyone who can reach the server can try to log in. "+
						"Bind it to 127.0.0.1, or drop the port and reach the database over the project's network", p)
			}
			if egress(cfg, svc) {
				add(name, RuleEgress, Suggestion,
					"could sit on a network with internal: true, which has no route out, so a database that is broken into cannot send data anywhere")
			}
		}
		argNames := make([]string, 0, len(svc.BuildArgs))
		for arg := range svc.BuildArgs {
			argNames = append(argNames, arg)
		}
		sort.Strings(argNames)
		for _, arg := range argNames {
			for _, m := range findSecrets(svc.BuildArgs[arg]) {
				add(name, RuleSecret, Warning,
					"passes what looks like %s (%s) in build arg %s, and build args stay readable in the image's history. Use a build secret instead",
					m.kind, m.mask, arg)
			}
		}
	}
	for _, f := range files {
		for i, line := range strings.Split(string(f.Data), "\n") {
			for _, m := range findSecrets(line) {
				out = append(out, Finding{Rule: RuleSecret, Level: Warning, Key: RuleSecret + ":" + f.Name,
					Message: fmt.Sprintf("%s line %d holds what looks like %s (%s). Move the value to .env and write ${NAME} in its place",
						f.Name, i+1, m.kind, m.mask)})
			}
		}
	}
	return out
}

// TrackedEnv reports each .env file Git tracks in a checkout. paths are
// relative to the project directory.
func TrackedEnv(paths []string) []Finding {
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	out := make([]Finding, 0, len(sorted))
	for _, p := range sorted {
		out = append(out, Finding{Rule: RuleEnvInGit, Level: Warning, Key: RuleEnvInGit + ":" + p,
			Message: fmt.Sprintf("%s is tracked by Git, so anyone who can read the repository can read its values. "+
				"Remove it with git rm --cached and list it in .gitignore", p)})
	}
	return out
}

// Apply splits findings into those still standing and those allow names.
// An entry names a finding's key ("privileged:web") or a whole rule
// ("privileged"); case and spaces around it are ignored.
func Apply(findings []Finding, allow []string) Report {
	names := map[string]bool{}
	for _, a := range allow {
		names[strings.ToLower(strings.TrimSpace(a))] = true
	}
	r := Report{Findings: []Finding{}, Silenced: []Finding{}, Notes: []string{}}
	for _, f := range findings {
		if names[strings.ToLower(f.Key)] || names[f.Rule] {
			r.Silenced = append(r.Silenced, f)
		} else {
			r.Findings = append(r.Findings, f)
		}
	}
	return r
}

func addedCaps(caps []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range caps {
		c = strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(c)), "CAP_")
		if riskyCaps[c] && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// socketPaths are where Docker and rootful Podman put their sockets. A
// bind of any directory above one hands the container the socket too.
var socketPaths = []string{"/var/run/docker.sock", "/run/docker.sock", "/run/podman/podman.sock"}

// holdsDockerSocket reports whether source is a directory that contains a
// Docker socket: /, /var, /var/run, /run and the like.
func holdsDockerSocket(source string) bool {
	dir := path.Clean(source)
	for _, sock := range socketPaths {
		if dir == "/" || strings.HasPrefix(sock, dir+"/") {
			return true
		}
	}
	return false
}

// readOnlyPaths are host paths images commonly read for the time zone,
// CA certificates and a machine ID. They hold nothing private, so
// reporting them, or a file under them, would only teach people to ignore
// the check. Mounted writable, they are reported like any other path.
var readOnlyPaths = []string{"/etc/localtime", "/etc/timezone", "/usr/share/zoneinfo",
	"/etc/ssl/certs", "/etc/pki/ca-trust", "/etc/machine-id"}

func harmlessReadOnly(m agent.Mount) bool {
	if !m.ReadOnly {
		return false
	}
	src := path.Clean(m.Source)
	for _, p := range readOnlyPaths {
		if src == p || strings.HasPrefix(src, p+"/") {
			return true
		}
	}
	return false
}

// dockerSocket matches Docker's socket and Podman's, which answers the
// same API.
func dockerSocket(source string) bool {
	base := path.Base(source)
	return base == "docker.sock" || base == "podman.sock"
}

// unconfined finds the security_opt entries that switch off seccomp or
// AppArmor. Docker accepts both ":" and "=".
func unconfined(opts []string) []string {
	var out []string
	for _, o := range opts {
		norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(o), "=", ":"))
		if norm == "seccomp:unconfined" || norm == "apparmor:unconfined" {
			out = append(out, o)
		}
	}
	return out
}

// isDatabase recognises the official database images by name only, so an
// exporter or admin tool beside a database is not mistaken for one.
func isDatabase(image string) bool {
	if engine, exact := dbdetect.Engine("", image); engine != "" && exact {
		return true
	}
	repo := strings.ToLower(image)
	repo, _, _ = strings.Cut(repo, "@")
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	switch repo[strings.LastIndex(repo, "/")+1:] {
	case "redis", "valkey", "mongo", "mongodb":
		return true
	}
	return false
}

// openPorts lists the host ports a service publishes on every interface:
// no host IP, or the wildcard addresses. A port Docker picks counts too.
func openPorts(svc agent.ResolvedService) []string {
	var out []string
	everywhere := func(ip string) bool {
		ip = strings.Trim(ip, "[]")
		return ip == "" || ip == "0.0.0.0" || ip == "::"
	}
	for _, p := range svc.PublishedPorts {
		if everywhere(p.HostIP) {
			out = append(out, p.Published)
		}
	}
	for _, p := range svc.RandomPorts {
		if everywhere(p.HostIP) {
			out = append(out, fmt.Sprintf("%d (on a host port Docker picks)", p.Target))
		}
	}
	return out
}

// egress reports whether the service joins a network with a route out. A
// service with no networks is on the project's default network, which has
// one. Any network_mode other than the default is out of scope: host is a
// warning of its own, and none or container: are not a network it joins.
func egress(cfg agent.ResolvedConfig, svc agent.ResolvedService) bool {
	if svc.NetworkMode != "" && svc.NetworkMode != "default" && svc.NetworkMode != "bridge" {
		return false
	}
	if len(svc.Networks) == 0 {
		return true
	}
	for _, key := range svc.Networks {
		if !cfg.Networks[key].Internal {
			return true
		}
	}
	return false
}
