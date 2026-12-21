// Package fake is a deterministic, in-memory implementation of agent.Agent
// for unit tests. It runs anywhere (no Docker, Windows-safe), records every
// call, and lets tests inject failures per operation.
package fake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"

	"filippo.io/age"
)

// Fake implements agent.Agent. The zero value is usable; configure fields
// before use and inspect Calls afterwards. Inject errors with Fail, keyed by
// operation name ("compose.up", "fs.write", "proxy.apply", ...).
type Fake struct {
	// RegistryLogins records host -> username for each docker login performed.
	RegistryLogins map[string]string
	mu             sync.Mutex
	eventSubs      []chan agent.DockerEvent

	Node agent.NodeInfo

	// Fail maps operation names to errors returned by that operation.
	Fail map[string]error
	// Calls records operation names in order, e.g. "compose.up(myproj)".
	Calls []string

	// Files is the in-memory project filesystem: project → relpath → content.
	Files map[string]map[string][]byte

	// HubTags returned by Docker().HubTags, keyed by namespace/name.
	HubTags map[string][]string

	// Containers returned by Docker().ListContainers.
	Containers []agent.Container
	// Statuses returned by Compose().PS, keyed by project.
	Statuses map[string][]agent.ServiceStatus
	// Resolved returned by Compose().Config, keyed by project.
	Resolved map[string]agent.ResolvedConfig
	// ComposeLog lines emitted to the LogSink of compose operations.
	ComposeLog []string

	// Routes last applied via Proxy().ApplyRoutes.
	Routes      []agent.Route
	PanelDomain string
	// ProxyAvailable controls Proxy().Available.
	ProxyAvailable bool
	// RoutesInstalled controls Proxy().RoutesInstalled. ApplyRoutes sets it;
	// clear it to stand for a Caddy reload.
	RoutesInstalled bool
	// Resume is what Proxy().ResumeState returns; empty means ResumeOn.
	Resume agent.CaddyResume

	// GitCommit is returned by Host().GitSync.
	GitCommit string
	// OffBranch lists commits GitSync treats as not on their branch, for
	// requests that set RequireOnBranch.
	OffBranch map[string]bool
	// History is each project's checkout as one line of commits, newest
	// first, for Host().GitLog. A commit not listed is unknown.
	History map[string][]agent.GitCommit
	// RemoteHeads is what Host().GitRemoteHead answers, keyed "url branch".
	RemoteHeads map[string]string
	// Tracked lists the files Git tracks in each project's checkout, as
	// paths relative to the project directory, for Host().GitTracked.
	Tracked map[string][]string
	// GitTrackedHangs makes Host().GitTracked wait for its context to end,
	// as a git ls-files on a stuck disk would.
	GitTrackedHangs bool

	// DownVolumes records the projects taken down with their volumes.
	DownVolumes []string
	// UpRequests records every Compose().Up request in order.
	UpRequests []agent.ComposeUpReq
	// UpGate, when set, holds every Compose().Up until it is closed or
	// receives, so a test can keep a deployment running.
	UpGate chan struct{}
	// CopiedVolumes records Docker().CopyVolume calls as "from>to".
	CopiedVolumes []string
	// Volumes is what Docker().VolumeSizes reports. A volume exists when it
	// is listed here.
	Volumes map[string]int64
	// VolumeFiles holds each volume's files, by Docker volume name, for
	// backups to copy and restores to put back.
	VolumeFiles map[string]map[string][]byte
	// VolumeBroken makes a backup's copy of the named volume fail with the
	// reason given, as a file changing under the copy does.
	VolumeBroken map[string]string
	// VolumeUsers makes a restore of the named volume refuse, as a running
	// container that mounts it does.
	VolumeUsers map[string]string
	// RestoredVolumes records the Docker names each restore put back.
	RestoredVolumes []string
	// DockerFree and ProjectsFree are the free bytes reported for Docker's
	// root directory and the projects volume.
	DockerFree   uint64
	ProjectsFree uint64

	// ExecScripts answer exec in a container, keyed by container ID, with
	// fixed output and exit code instead of the echo. ExecInput collects what
	// was written to a scripted session started with Stdin, and ExecCmds the
	// shell command each scripted session ran.
	ExecScripts map[string]ExecScript
	ExecInput   map[string][]byte
	ExecCmds    map[string][]string
	// ExecFunc, when set, answers an exec before ExecScripts: ok false
	// falls through. It lets one container answer each command its own way.
	ExecFunc func(containerID string, cmd []string) (ExecScript, bool)

	// Scratch holds the containers StartScratch made and RemoveScratch has
	// not removed, mapped to the container each copies; ScratchMemory is the
	// memory each was given.
	Scratch       map[string]string
	ScratchMemory map[string]int64
	// CorruptArchives makes ArchiveSHA256 report a different hash.
	CorruptArchives map[string]bool
	// EncryptedTo maps an encrypted archive's path to the recipients it
	// was made for; DecryptArchive opens it with a matching age secret key.
	// TamperedArchives fail DecryptArchive's authentication check.
	EncryptedTo      map[string][]string
	TamperedArchives map[string]bool

	// Archives maps archive paths to project-file snapshots.
	Archives map[string]map[string][]byte
	// Spools maps SpoolFile paths to their contents until RemoveArchive.
	Spools map[string][]byte

	// Hashes is what Compose().ConfigHashes returns, keyed by project, and
	// HashFiles records the extra files each call layered.
	Hashes    map[string]map[string]string
	HashFiles map[string][]string
	// Unmatched is what Compose().UnmatchedHashes returns, keyed by project.
	Unmatched map[string]map[string]bool
	// ImageIDs maps an image reference to its local ID for Docker().ImageID;
	// a reference not in it is an error, as an image not pulled is.
	ImageIDs map[string]string
	// Stats, keyed by container ID or name, is what Docker().Stats reports;
	// an ID not in it is left out, as a container that has gone is.
	Stats map[string]agent.ContainerStats
	// Disk is what Docker().DiskUsage reports.
	Disk agent.DiskUsage
	// LogLines, keyed by container ID, replace the single default line
	// Docker().Logs emits. Logs honours Tail and Since over them.
	LogLines map[string][]agent.LogLine
	// LogOpts records the options of each Logs call, keyed by container ID.
	LogOpts map[string][]agent.LogOpts

	Metrics       agent.HostMetrics
	HTTPResponses map[string]agent.HTTPCheckResult
	// Probes is what Host().ProbeDomain returns, keyed by hostname; a
	// hostname not in it gets HealthyProbe, so domains read as working.
	Probes      map[string]agent.DomainProbe
	ImageUsage  agent.ImageDiskUsage
	PruneResult agent.ImagePruneResult
	// PruneReqs records each PruneImages request; CacheKeeps the limit of
	// each PruneBuildCache call.
	PruneReqs   []agent.ImagePruneReq
	CacheResult agent.BuildCachePruneResult
	CacheKeeps  []int64
}

var _ agent.Agent = (*Fake)(nil)

func New() *Fake {
	return &Fake{
		Node: agent.NodeInfo{
			Hostname: "fake-node", OS: "linux", Arch: "amd64",
			DockerVersion: "27.0.0", ComposeVersion: "2.30.0", CaddyVersion: "2.8.0",
		},
		Fail:             map[string]error{},
		Files:            map[string]map[string][]byte{},
		Statuses:         map[string][]agent.ServiceStatus{},
		Resolved:         map[string]agent.ResolvedConfig{},
		ProxyAvailable:   true,
		GitCommit:        "0000000000000000000000000000000000000000",
		Archives:         map[string]map[string][]byte{},
		EncryptedTo:      map[string][]string{},
		TamperedArchives: map[string]bool{},
		Spools:           map[string][]byte{},
		HTTPResponses:    map[string]agent.HTTPCheckResult{},
		OffBranch:        map[string]bool{},
		History:          map[string][]agent.GitCommit{},
		RemoteHeads:      map[string]string{},
		Volumes:          map[string]int64{},
		VolumeFiles:      map[string]map[string][]byte{},
		VolumeBroken:     map[string]string{},
		VolumeUsers:      map[string]string{},
		ExecScripts:      map[string]ExecScript{},
		ExecInput:        map[string][]byte{},
		ExecCmds:         map[string][]string{},
		Scratch:          map[string]string{},
		ScratchMemory:    map[string]int64{},
		CorruptArchives:  map[string]bool{},
		Hashes:           map[string]map[string]string{},
		HashFiles:        map[string][]string{},
		Unmatched:        map[string]map[string]bool{},
		ImageIDs:         map[string]string{},
		LogLines:         map[string][]agent.LogLine{},
		LogOpts:          map[string][]agent.LogOpts{},
		DockerFree:       100 << 30,
		ProjectsFree:     100 << 30,
	}
}

func (f *Fake) record(op string, err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, op)
	if err != nil {
		return err
	}
	// Fail lookup uses the op name without arguments.
	key := op
	if i := strings.IndexByte(op, '('); i >= 0 {
		key = op[:i]
	}
	return f.Fail[key]
}

// DropRoutes forgets the applied routes, as a Caddy reload does. It is safe
// to call while another goroutine uses the fake.
func (f *Fake) DropRoutes() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Routes = nil
	f.RoutesInstalled = false
}

func (f *Fake) emit(out agent.LogSink, lines ...string) {
	if out == nil {
		return
	}
	for _, l := range lines {
		out(agent.LogLine{Stream: "stdout", Text: l, Time: time.Unix(0, 0)})
	}
}

func (f *Fake) Ping(ctx context.Context) (agent.NodeInfo, error) {
	return f.Node, f.record("ping", nil)
}

func (f *Fake) Compose() agent.ComposeAgent { return composeFake{f} }
func (f *Fake) Docker() agent.DockerAgent   { return dockerFake{f} }
func (f *Fake) Proxy() agent.ProxyAgent     { return proxyFake{f} }
func (f *Fake) FS() agent.FSAgent           { return fsFake{f} }
func (f *Fake) Exec() agent.ExecAgent       { return execFake{f} }
func (f *Fake) Host() agent.HostAgent       { return hostFake{f} }

// ---------------------------------------------------------------------------

type composeFake struct{ f *Fake }

func (c composeFake) Up(ctx context.Context, req agent.ComposeUpReq, out agent.LogSink) error {
	if err := c.f.record(fmt.Sprintf("compose.up(%s)", req.Project), nil); err != nil {
		return err
	}
	c.f.mu.Lock()
	c.f.UpRequests = append(c.f.UpRequests, req)
	gate := c.f.UpGate
	c.f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.f.emit(out, c.f.ComposeLog...)
	return nil
}

func (c composeFake) Create(ctx context.Context, project string, out agent.LogSink) error {
	return c.f.record(fmt.Sprintf("compose.create(%s)", project), nil)
}

func (c composeFake) Down(ctx context.Context, project string, removeVolumes bool, out agent.LogSink) error {
	if err := c.f.record(fmt.Sprintf("compose.down(%s)", project), nil); err != nil {
		return err
	}
	if removeVolumes {
		c.f.mu.Lock()
		c.f.DownVolumes = append(c.f.DownVolumes, project)
		c.f.mu.Unlock()
	}
	return nil
}

func (c composeFake) Stop(ctx context.Context, project string, out agent.LogSink) error {
	return c.f.record(fmt.Sprintf("compose.stop(%s)", project), nil)
}

func (c composeFake) Restart(ctx context.Context, project string, out agent.LogSink) error {
	return c.f.record(fmt.Sprintf("compose.restart(%s)", project), nil)
}

func (c composeFake) Pull(ctx context.Context, project string, out agent.LogSink) error {
	if err := c.f.record(fmt.Sprintf("compose.pull(%s)", project), nil); err != nil {
		return err
	}
	c.f.emit(out, "Pulling images...")
	return nil
}

func (c composeFake) Build(ctx context.Context, project string, out agent.LogSink) error {
	return c.f.record(fmt.Sprintf("compose.build(%s)", project), nil)
}

func (c composeFake) PS(ctx context.Context, project string) ([]agent.ServiceStatus, error) {
	if err := c.f.record(fmt.Sprintf("compose.ps(%s)", project), nil); err != nil {
		return nil, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	// A copy, as compose ps returns a fresh list each call.
	return slices.Clone(c.f.Statuses[project]), nil
}

func (c composeFake) Config(ctx context.Context, project string) (agent.ResolvedConfig, error) {
	if err := c.f.record(fmt.Sprintf("compose.config(%s)", project), nil); err != nil {
		return agent.ResolvedConfig{}, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	cfg := c.f.Resolved[project]
	if cfg.Files == nil {
		// As the local agent does: the project file, compose.yml if only
		// that exists, then the first override present.
		cfg.Files = []string{"compose.yaml"}
		if _, ok := c.f.Files[project]["compose.yaml"]; !ok {
			if _, ok := c.f.Files[project]["compose.yml"]; ok {
				cfg.Files[0] = "compose.yml"
			}
		}
		for _, name := range []string{"compose.override.yml", "compose.override.yaml",
			"docker-compose.override.yml", "docker-compose.override.yaml"} {
			if _, ok := c.f.Files[project][name]; ok {
				cfg.Files = append(cfg.Files, name)
				break
			}
		}
	}
	return cfg, nil
}

func (c composeFake) ConfigHashes(ctx context.Context, project string, extraFiles []string) (map[string]string, error) {
	if err := c.f.record(fmt.Sprintf("compose.hashes(%s)", project), nil); err != nil {
		return nil, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.HashFiles[project] = slices.Clone(extraFiles)
	return maps.Clone(c.f.Hashes[project]), nil
}

func (c composeFake) UnmatchedHashes(ctx context.Context, project string, extraFiles []string) (map[string]bool, error) {
	if err := c.f.record(fmt.Sprintf("compose.unmatched(%s)", project), nil); err != nil {
		return nil, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	return maps.Clone(c.f.Unmatched[project]), nil
}

// ---------------------------------------------------------------------------

type dockerFake struct{ f *Fake }

func (d dockerFake) ListContainers(ctx context.Context, filter agent.ContainerFilter) ([]agent.Container, error) {
	if err := d.f.record("docker.list", nil); err != nil {
		return nil, err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	if filter.ComposeProject == "" {
		return d.f.Containers, nil
	}
	var out []agent.Container
	for _, c := range d.f.Containers {
		if c.ComposeProject == filter.ComposeProject {
			out = append(out, c)
		}
	}
	return out, nil
}

func (d dockerFake) Logs(ctx context.Context, id string, opts agent.LogOpts, out agent.LogSink) error {
	if err := d.f.record(fmt.Sprintf("docker.logs(%s)", id), nil); err != nil {
		return err
	}
	d.f.mu.Lock()
	d.f.LogOpts[id] = append(d.f.LogOpts[id], opts)
	lines, scripted := d.f.LogLines[id]
	lines = slices.Clone(lines)
	d.f.mu.Unlock()
	if !scripted {
		d.f.emit(out, "log line from "+id)
		return nil
	}
	if !opts.Since.IsZero() {
		var after []agent.LogLine
		for _, l := range lines {
			if !l.Time.Before(opts.Since) {
				after = append(after, l)
			}
		}
		lines = after
	} else {
		tail := opts.Tail
		if tail <= 0 {
			tail = 200
		}
		if len(lines) > tail {
			lines = lines[len(lines)-tail:]
		}
	}
	for _, l := range lines {
		out(l)
	}
	return nil
}

func (d dockerFake) ImageID(ctx context.Context, ref string) (string, error) {
	if err := d.f.record(fmt.Sprintf("docker.imageid(%s)", ref), nil); err != nil {
		return "", err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	id, ok := d.f.ImageIDs[ref]
	if !ok {
		return "", fmt.Errorf("no such image: %s", ref)
	}
	return id, nil
}

func (d dockerFake) HubTags(ctx context.Context, repository, contains string) ([]string, error) {
	if err := d.f.record(fmt.Sprintf("docker.hubtags(%s)", repository), nil); err != nil {
		return nil, err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	tags, ok := d.f.HubTags[repository]
	if !ok {
		return nil, fmt.Errorf("docker hub: repository not found or not public")
	}
	var out []string
	for _, t := range tags {
		if strings.Contains(t, contains) {
			out = append(out, t)
		}
	}
	return out, nil
}

func (d dockerFake) DiskUsage(ctx context.Context) (agent.DiskUsage, error) {
	if err := d.f.record("docker.df", nil); err != nil {
		return agent.DiskUsage{}, err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	return d.f.Disk, nil
}

func (d dockerFake) Stats(ctx context.Context, ids []string, withCPU bool) ([]agent.ContainerStats, error) {
	if err := d.f.record("docker.stats", nil); err != nil {
		return nil, err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	out := make([]agent.ContainerStats, 0, len(ids))
	for _, id := range ids {
		if s, ok := d.f.Stats[id]; ok {
			s.ContainerID = id
			if !withCPU {
				s.CPUPercent = 0
			}
			out = append(out, s)
		}
	}
	return out, nil
}

func (d dockerFake) ImageTag(ctx context.Context, source, target string) error {
	return d.f.record(fmt.Sprintf("docker.tag(%s,%s)", source, target), nil)
}

func (d dockerFake) ImageDigest(ctx context.Context, ref string) (string, error) {
	if err := d.f.record(fmt.Sprintf("docker.digest(%s)", ref), nil); err != nil {
		return "", err
	}
	return "sha256:" + strings.Repeat("0", 64), nil
}

func (d dockerFake) ImageDiskUsage(ctx context.Context) (agent.ImageDiskUsage, error) {
	return d.f.ImageUsage, d.f.record("docker.diskusage", nil)
}

func (d dockerFake) PruneImages(ctx context.Context, req agent.ImagePruneReq) (agent.ImagePruneResult, error) {
	d.f.mu.Lock()
	d.f.PruneReqs = append(d.f.PruneReqs, req)
	d.f.mu.Unlock()
	return d.f.PruneResult, d.f.record("docker.prune", nil)
}

func (d dockerFake) PruneBuildCache(ctx context.Context, keepBytes int64) (agent.BuildCachePruneResult, error) {
	d.f.mu.Lock()
	d.f.CacheKeeps = append(d.f.CacheKeeps, keepBytes)
	d.f.mu.Unlock()
	return d.f.CacheResult, d.f.record("docker.buildcache_prune", nil)
}

func (d dockerFake) Events(ctx context.Context, out func(agent.DockerEvent)) error {
	if err := d.f.record("docker.events", nil); err != nil {
		return err
	}
	ch := make(chan agent.DockerEvent, 16)
	d.f.mu.Lock()
	d.f.eventSubs = append(d.f.eventSubs, ch)
	d.f.mu.Unlock()
	defer func() {
		d.f.mu.Lock()
		for i, c := range d.f.eventSubs {
			if c == ch {
				d.f.eventSubs = append(d.f.eventSubs[:i], d.f.eventSubs[i+1:]...)
				break
			}
		}
		d.f.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-ch:
			out(ev)
		}
	}
}

// EmitDockerEvent sends ev to every running Docker().Events call. It
// returns how many received it.
func (f *Fake) EmitDockerEvent(ev agent.DockerEvent) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ch := range f.eventSubs {
		ch <- ev
	}
	return len(f.eventSubs)
}

// ---------------------------------------------------------------------------

type proxyFake struct{ f *Fake }

func (p proxyFake) Available(ctx context.Context) (agent.ProxyInfo, error) {
	if err := p.f.record("proxy.available", ctx.Err()); err != nil {
		return agent.ProxyInfo{}, err
	}
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	return agent.ProxyInfo{Available: p.f.ProxyAvailable, Version: "2.8.0"}, nil
}

func (p proxyFake) ApplyRoutes(ctx context.Context, routes []agent.Route) error {
	if err := p.f.record("proxy.apply", nil); err != nil {
		return err
	}
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	p.f.Routes = append([]agent.Route(nil), routes...)
	p.f.RoutesInstalled = true
	return nil
}

func (p proxyFake) RoutesInstalled(ctx context.Context) (bool, error) {
	if err := p.f.record("proxy.installed", nil); err != nil {
		return false, err
	}
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	return p.f.RoutesInstalled, nil
}

func (p proxyFake) ResumeState(ctx context.Context) (agent.CaddyResume, error) {
	if err := p.f.record("proxy.resume", nil); err != nil {
		return "", err
	}
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	if p.f.Resume == "" {
		return agent.ResumeOn, nil
	}
	return p.f.Resume, nil
}

func (p proxyFake) CurrentRoutes(ctx context.Context) ([]agent.Route, error) {
	if err := p.f.record("proxy.current", nil); err != nil {
		return nil, err
	}
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	return append([]agent.Route(nil), p.f.Routes...), nil
}

func (p proxyFake) ApplyPanelDomain(ctx context.Context, hostname string) error {
	if err := p.f.record("proxy.panel("+hostname+")", nil); err != nil {
		return err
	}
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	p.f.PanelDomain = hostname
	return nil
}

// ---------------------------------------------------------------------------

type fsFake struct{ f *Fake }

func (s fsFake) DiscoverProjects(ctx context.Context) ([]string, error) {
	if err := s.f.record("fs.discover", nil); err != nil {
		return nil, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	var out []string
	for name, files := range s.f.Files {
		if !agent.ValidProjectName(name) {
			continue
		}
		if _, ok := files["compose.yaml"]; !ok {
			if _, ok = files["compose.yml"]; !ok {
				continue
			}
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

func (s fsFake) SkippedProjects(ctx context.Context) ([]agent.SkippedProject, error) {
	if err := s.f.record("fs.skipped", nil); err != nil {
		return nil, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	var out []agent.SkippedProject
	for name, files := range s.f.Files {
		reason := agent.SkipReason(name, func(file string) bool {
			_, ok := files[file]
			return ok
		})
		if reason != "" {
			out = append(out, agent.SkippedProject{Name: name, Reason: reason})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// validRel rejects absolute and traversal paths, mirroring agent/local.
func validRel(rel string) error {
	clean := path.Clean(strings.ReplaceAll(rel, "\\", "/"))
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("invalid path %q", rel)
	}
	return nil
}

func (s fsFake) ReadFile(ctx context.Context, project, rel string) ([]byte, error) {
	if err := s.f.record(fmt.Sprintf("fs.read(%s,%s)", project, rel), validRel(rel)); err != nil {
		return nil, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	data, ok := s.f.Files[project][rel]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return append([]byte(nil), data...), nil
}

func (s fsFake) WriteFile(ctx context.Context, project, rel string, data []byte, mode fs.FileMode) error {
	if err := s.f.record(fmt.Sprintf("fs.write(%s,%s)", project, rel), validRel(rel)); err != nil {
		return err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.f.Files[project] == nil {
		s.f.Files[project] = map[string][]byte{}
	}
	s.f.Files[project][rel] = append([]byte(nil), data...)
	return nil
}

func (s fsFake) List(ctx context.Context, project, rel string) ([]agent.FileInfo, error) {
	if err := s.f.record(fmt.Sprintf("fs.list(%s,%s)", project, rel), validRel(rel)); err != nil {
		return nil, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	var out []agent.FileInfo
	for name, data := range s.f.Files[project] {
		out = append(out, agent.FileInfo{Name: name, Size: int64(len(data))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s fsFake) EnsureProject(ctx context.Context, project string) (string, error) {
	var invalid error
	if !agent.ValidProjectName(project) {
		invalid = fmt.Errorf("invalid project name %q", project)
	}
	if err := s.f.record(fmt.Sprintf("fs.ensure(%s)", project), invalid); err != nil {
		return "", err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.f.Files[project] == nil {
		s.f.Files[project] = map[string][]byte{}
	}
	return "/fake/projects/" + project, nil
}

func (s fsFake) SpoolFile(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := s.f.record("fs.spool", nil); err != nil {
		return "", 0, err
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return "", 0, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	path := fmt.Sprintf("/fake/backups/.windlass-spool-%d", len(s.f.Spools)+len(s.f.Archives))
	s.f.Spools[path] = data
	return path, int64(len(data)), nil
}

func (s fsFake) ArchiveProject(ctx context.Context, project string, req agent.ArchiveReq) (agent.ArchiveInfo, error) {
	if err := s.f.record(fmt.Sprintf("fs.archive(%s)", project), nil); err != nil {
		return agent.ArchiveInfo{}, err
	}
	// Like the real agent, a key age cannot parse fails the archive.
	for _, r := range req.Recipients {
		if _, err := age.ParseRecipients(strings.NewReader(r)); err != nil {
			return agent.ArchiveInfo{}, fmt.Errorf("encryption key: %w", err)
		}
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	files, ok := s.f.Files[project]
	if !ok {
		return agent.ArchiveInfo{}, fs.ErrNotExist
	}
	snapshot := map[string][]byte{}
	var size int64
	var skipped []agent.SkippedPath
	for name, data := range files {
		if under, reason := skippedBy(req.Skip, name); under != "" {
			if !slices.ContainsFunc(skipped, func(p agent.SkippedPath) bool { return p.Path == under }) {
				skipped = append(skipped, agent.SkippedPath{Path: under, Kind: agent.SkipRequested, Reason: reason})
			}
			continue
		}
		snapshot[name] = append([]byte(nil), data...)
		size += int64(len(data))
	}
	slices.SortFunc(skipped, func(a, b agent.SkippedPath) int { return strings.Compare(a.Path, b.Path) })
	for name, src := range req.ExtraFiles {
		data, ok := s.f.Spools[src]
		if !ok {
			return agent.ArchiveInfo{}, fmt.Errorf("extra %s: no spooled file %s", name, src)
		}
		snapshot[name] = append([]byte(nil), data...)
		size += int64(len(data))
	}
	var results []agent.VolumeResult
	var archived []fakeVolume
	for _, v := range req.Volumes {
		res := agent.VolumeResult{Key: v.Key, Name: v.Name, Status: agent.VolumeIncluded}
		if _, ok := s.f.Volumes[v.Name]; !ok {
			res.Status, res.Reason = agent.VolumeSkipped, "Docker has no volume "+v.Name+" yet"
			results = append(results, res)
			continue
		}
		fv := fakeVolume{Key: v.Key, Name: v.Name, Status: agent.VolumeIncluded}
		if reason, ok := s.f.VolumeBroken[v.Name]; ok {
			res.Status, res.Reason = agent.VolumeFailed, reason
			fv.Status = agent.VolumeFailed
		}
		for name, data := range s.f.VolumeFiles[v.Name] {
			snapshot[agent.VolumesArchiveDir+"/"+v.Key+"/"+name] = append([]byte(nil), data...)
			res.Size += int64(len(data))
			size += int64(len(data))
		}
		results = append(results, res)
		archived = append(archived, fv)
	}
	if len(archived) > 0 {
		raw, err := json.Marshal(archived)
		if err != nil {
			return agent.ArchiveInfo{}, err
		}
		snapshot[VolumesManifestPath] = raw
	}
	path := fmt.Sprintf("/fake/backups/%s-%d.tar.gz", project, len(s.f.Archives))
	if len(req.Recipients) > 0 {
		path += ".age"
		s.f.EncryptedTo[path] = slices.Clone(req.Recipients)
	}
	s.f.Archives[path] = snapshot
	if len(skipped) > 0 {
		// As the real archive does, the snapshot carries what it left out.
		manifest, err := json.Marshal(skipped)
		if err != nil {
			return agent.ArchiveInfo{}, err
		}
		snapshot[ManifestPath] = manifest
	}
	return agent.ArchiveInfo{Path: path, Size: size, Skipped: skipped, Volumes: results, SHA256: fakeSHA(path)}, nil
}

// fakeSHA is a fake archive's hash: the SHA-256 of its path.
func fakeSHA(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

func (s fsFake) OpenArchive(ctx context.Context, archivePath string) (io.ReadCloser, error) {
	if err := s.f.record("fs.openarchive("+archivePath+")", nil); err != nil {
		return nil, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	data, ok := s.f.Spools[archivePath]
	if !ok {
		return nil, fmt.Errorf("open %s: %w", archivePath, fs.ErrNotExist)
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (s fsFake) ArchiveSHA256(ctx context.Context, archivePath string) (string, error) {
	if err := s.f.record("fs.archivesha256("+archivePath+")", nil); err != nil {
		return "", err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if s.f.CorruptArchives[archivePath] {
		return fakeSHA(archivePath + " corrupted"), nil
	}
	return fakeSHA(archivePath), nil
}

// ManifestPath is where a fake archive snapshot keeps the paths it left
// out, as JSON, and VolumesManifestPath the volumes it copied.
const (
	ManifestPath        = ".windlass/backup/manifest.json"
	VolumesManifestPath = ".windlass/backup/volumes.json"
)

// fakeVolume is a volume as a fake archive snapshot records it.
type fakeVolume struct {
	Key, Name, Status string
}

func skipMap(skipped []agent.SkippedPath) map[string]string {
	m := make(map[string]string, len(skipped))
	for _, s := range skipped {
		m[s.Path] = s.Reason
	}
	return m
}

// skippedBy returns the entry of skip that name is at or under, and its
// reason.
func skippedBy(skip map[string]string, name string) (string, string) {
	for p, reason := range skip {
		if name == p || strings.HasPrefix(name, p+"/") {
			return p, reason
		}
	}
	return "", ""
}

func (s fsFake) BackupsDir(ctx context.Context) (string, error) {
	return "/fake/backups", s.f.record("fs.backupsdir", nil)
}

func (s fsFake) RemoveArchive(ctx context.Context, archivePath string) error {
	if err := s.f.record(fmt.Sprintf("fs.rmarchive(%s)", archivePath), nil); err != nil {
		return err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	delete(s.f.Archives, archivePath)
	delete(s.f.Spools, archivePath)
	return nil
}

// DecryptArchive checks identity against the recipients the archive was
// made for, with the real age parser, and puts a plain copy of the snapshot
// at the archive's path plus ".plain".
func (s fsFake) DecryptArchive(ctx context.Context, archivePath, identity string) (string, error) {
	if err := s.f.record("fs.decrypt("+archivePath+")", nil); err != nil {
		return "", err
	}
	ids, err := age.ParseIdentities(strings.NewReader(identity))
	if err != nil {
		return "", agent.ErrNotAKey
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	snapshot, ok := s.f.Archives[archivePath]
	if !ok {
		return "", fs.ErrNotExist
	}
	match := false
	for _, id := range ids {
		if x, ok := id.(*age.X25519Identity); ok && slices.Contains(s.f.EncryptedTo[archivePath], x.Recipient().String()) {
			match = true
		}
	}
	if !match {
		return "", agent.ErrWrongKey
	}
	if s.f.TamperedArchives[archivePath] {
		return "", errors.New("the archive failed age's authentication check")
	}
	plain := archivePath + ".plain"
	s.f.Archives[plain] = snapshot
	return plain, nil
}

func (s fsFake) RestoreProject(ctx context.Context, project, archivePath string, volumes []string) error {
	if err := s.f.record(fmt.Sprintf("fs.restore(%s)", project), nil); err != nil {
		return err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	snapshot, ok := s.f.Archives[archivePath]
	if !ok {
		return fs.ErrNotExist
	}
	var archived []fakeVolume
	if raw, ok := snapshot[VolumesManifestPath]; ok {
		if err := json.Unmarshal(raw, &archived); err != nil {
			return err
		}
	}
	var putBack []fakeVolume
	for _, key := range volumes {
		i := slices.IndexFunc(archived, func(v fakeVolume) bool { return v.Key == key })
		if i < 0 {
			return fmt.Errorf("stopped before changing anything: this backup does not hold volume %s", key)
		}
		if archived[i].Status != agent.VolumeIncluded {
			return fmt.Errorf("stopped before changing anything: this backup's copy of volume %s is incomplete", key)
		}
		if user, ok := s.f.VolumeUsers[archived[i].Name]; ok {
			return fmt.Errorf("stopped before changing anything: container %s uses volume %s", user, archived[i].Name)
		}
		putBack = append(putBack, archived[i])
	}
	for _, v := range putBack {
		prefix := agent.VolumesArchiveDir + "/" + v.Key + "/"
		files := map[string][]byte{}
		var size int64
		for name, data := range snapshot {
			if rest, ok := strings.CutPrefix(name, prefix); ok {
				files[rest] = append([]byte(nil), data...)
				size += int64(len(data))
			}
		}
		s.f.VolumeFiles[v.Name] = files
		s.f.Volumes[v.Name] = size
		s.f.RestoredVolumes = append(s.f.RestoredVolumes, v.Name)
	}
	var skipped []agent.SkippedPath
	if raw, ok := snapshot[ManifestPath]; ok {
		if err := json.Unmarshal(raw, &skipped); err != nil {
			return err
		}
	}
	restored := map[string][]byte{}
	for name, data := range snapshot {
		if name == ManifestPath || name == VolumesManifestPath || strings.HasPrefix(name, agent.VolumesArchiveDir+"/") {
			continue
		}
		if under, _ := skippedBy(skipMap(skipped), name); under != "" {
			return fmt.Errorf("archive holds %s, which its manifest says it left out", name)
		}
		restored[name] = append([]byte(nil), data...)
	}
	for name, data := range s.f.Files[project] {
		if under, _ := skippedBy(skipMap(skipped), name); under != "" {
			restored[name] = data
		}
	}
	s.f.Files[project] = restored
	return nil
}

func (s fsFake) CopyProject(ctx context.Context, from, to string, skip []string) ([]string, error) {
	if err := s.f.record(fmt.Sprintf("fs.copy(%s,%s)", from, to), nil); err != nil {
		return nil, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	src, ok := s.f.Files[from]
	if !ok {
		return nil, fs.ErrNotExist
	}
	if s.f.Files[to] == nil {
		return nil, fs.ErrNotExist
	}
	for name, data := range src {
		top, _, _ := strings.Cut(name, "/")
		if !slices.Contains(skip, top) {
			s.f.Files[to][name] = append([]byte(nil), data...)
		}
	}
	return nil, nil
}

func (s fsFake) Usage(ctx context.Context, project string, skip []string) (int64, error) {
	if err := s.f.record(fmt.Sprintf("fs.usage(%s)", project), nil); err != nil {
		return 0, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	var total int64
	for name, data := range s.f.Files[project] {
		top, _, _ := strings.Cut(name, "/")
		if !slices.Contains(skip, top) {
			total += int64(len(data))
		}
	}
	return total, nil
}

func (s fsFake) FreeSpace(ctx context.Context) (uint64, error) {
	if err := s.f.record("fs.free", nil); err != nil {
		return 0, err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	return s.f.ProjectsFree, nil
}

func (s fsFake) RemoveProject(ctx context.Context, project string) error {
	if err := s.f.record(fmt.Sprintf("fs.remove(%s)", project), nil); err != nil {
		return err
	}
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	delete(s.f.Files, project)
	return nil
}

// ---------------------------------------------------------------------------

type execFake struct{ f *Fake }

// Start returns a session that echoes writes back to its output.
func (e execFake) Start(ctx context.Context, req agent.ExecReq) (agent.ExecSession, error) {
	if err := e.f.record(fmt.Sprintf("exec.start(%s)", req.ContainerID), nil); err != nil {
		return nil, err
	}
	e.f.mu.Lock()
	script, ok := e.f.ExecScripts[req.ContainerID]
	if e.f.ExecFunc != nil {
		if fs, fok := e.f.ExecFunc(req.ContainerID, req.Cmd); fok {
			script, ok = fs, true
		}
	}
	if ok {
		e.f.ExecCmds[req.ContainerID] = append(e.f.ExecCmds[req.ContainerID], strings.Join(req.Cmd, " "))
	}
	e.f.mu.Unlock()
	if ok {
		return newScriptedSession(ctx, e.f, req, script), nil
	}
	return newEchoSession(), nil
}

// ExecScript is a scripted exec session's output and exit code. Stderr, with
// a non-zero Exit, is the message Wait's error carries, as the local agent's
// does.
type ExecScript struct {
	Output string
	Exit   int
	Stderr string
}

// scriptedSession prints its script and exits. With Stdin it first reads
// until CloseWrite, keeping the input in Fake.ExecInput.
type scriptedSession struct {
	f      *Fake
	id     string
	script ExecScript
	out    chan []byte
	inDone chan struct{}
	// done is closed by Close; finished once the output has ended. Only the
	// session's goroutine closes out, so a send never meets a closed channel.
	done     chan struct{}
	finished chan struct{}
	once     sync.Once
	inOnce   sync.Once
}

func newScriptedSession(ctx context.Context, f *Fake, req agent.ExecReq, script ExecScript) *scriptedSession {
	s := &scriptedSession{f: f, id: req.ContainerID, script: script, out: make(chan []byte, 1),
		inDone: make(chan struct{}), done: make(chan struct{}), finished: make(chan struct{})}
	if !req.Stdin {
		s.inOnce.Do(func() { close(s.inDone) })
	}
	// A cancelled context ends the session, as it kills a real exec.
	go func() {
		select {
		case <-s.inDone:
		case <-s.done:
		case <-ctx.Done():
		}
		if script.Output != "" {
			select {
			case s.out <- []byte(script.Output):
			case <-s.done:
			case <-ctx.Done():
			}
		}
		close(s.out)
		close(s.finished)
	}()
	return s
}

func (s *scriptedSession) Write(p []byte) error {
	select {
	case <-s.inDone:
		return fmt.Errorf("input closed")
	default:
	}
	s.f.mu.Lock()
	s.f.ExecInput[s.id] = append(s.f.ExecInput[s.id], p...)
	s.f.mu.Unlock()
	return nil
}

func (s *scriptedSession) CloseWrite() error {
	s.inOnce.Do(func() { close(s.inDone) })
	return nil
}

func (s *scriptedSession) Resize(cols, rows uint16) error { return nil }
func (s *scriptedSession) Output() <-chan []byte          { return s.out }

func (s *scriptedSession) Wait() (int, error) {
	<-s.finished
	if s.script.Exit != 0 {
		if s.script.Stderr != "" {
			return s.script.Exit, fmt.Errorf("exit status %d: %s", s.script.Exit, s.script.Stderr)
		}
		return s.script.Exit, fmt.Errorf("exit %d", s.script.Exit)
	}
	return 0, nil
}

func (s *scriptedSession) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

type echoSession struct {
	out    chan []byte
	done   chan struct{}
	closed sync.Once
}

func newEchoSession() *echoSession {
	return &echoSession{out: make(chan []byte, 16), done: make(chan struct{})}
}

func (s *echoSession) Write(p []byte) error {
	select {
	case s.out <- append([]byte(nil), p...):
		return nil
	case <-s.done:
		return fmt.Errorf("session closed")
	}
}

// CloseWrite ends the input, which ends an echo.
func (s *echoSession) CloseWrite() error { return s.Close() }

func (s *echoSession) Resize(cols, rows uint16) error { return nil }
func (s *echoSession) Output() <-chan []byte          { return s.out }

func (s *echoSession) Wait() (int, error) {
	<-s.done
	return 0, nil
}

func (s *echoSession) Close() error {
	s.closed.Do(func() {
		close(s.done)
		close(s.out)
	})
	return nil
}

// ---------------------------------------------------------------------------

type hostFake struct{ f *Fake }

func (h hostFake) Metrics(ctx context.Context) (agent.HostMetrics, error) {
	if err := h.f.record("host.metrics", nil); err != nil {
		return agent.HostMetrics{}, err
	}
	return h.f.Metrics, nil
}

func (h hostFake) HTTPCheck(ctx context.Context, req agent.HTTPCheckReq) (agent.HTTPCheckResult, error) {
	call := "host.httpcheck(" + req.URL + ")"
	if req.Dial != "" {
		call = "host.httpcheck(" + req.URL + " via " + req.Dial + ")"
	}
	if err := h.f.record(call, nil); err != nil {
		return agent.HTTPCheckResult{}, err
	}
	response, ok := h.f.HTTPResponses[req.URL]
	if !ok {
		return agent.HTTPCheckResult{StatusCode: 200}, nil
	}
	return response, nil
}

func (h hostFake) ProbeDomain(ctx context.Context, hostname string) (agent.DomainProbe, error) {
	if err := h.f.record("host.probedomain("+hostname+")", nil); err != nil {
		return agent.DomainProbe{}, err
	}
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if p, ok := h.f.Probes[hostname]; ok {
		return p, nil
	}
	return HealthyProbe(time.Now()), nil
}

// HealthyProbe is a domain whose DNS points at the server, with Caddy
// listening and a trusted certificate 60 days from expiry.
func HealthyProbe(now time.Time) agent.DomainProbe {
	return agent.DomainProbe{
		Addresses: []string{"203.0.113.10"}, Local: []string{"203.0.113.10"}, Outbound: "203.0.113.10",
		Listen80: true, Listen443: true,
		Cert: &agent.CertInfo{Issuer: "Let's Encrypt R11", NotAfter: now.Add(60 * 24 * time.Hour).UTC(), Trusted: true},
	}
}

func (h hostFake) GitSync(ctx context.Context, req agent.GitSyncReq, out agent.LogSink) (agent.GitSyncResult, error) {
	if err := h.f.record(fmt.Sprintf("host.gitsync(%s)", req.Project), nil); err != nil {
		return agent.GitSyncResult{}, err
	}
	h.f.mu.Lock()
	off := h.f.OffBranch[req.Commit]
	h.f.mu.Unlock()
	if req.RequireOnBranch && off {
		return agent.GitSyncResult{}, agent.ErrNotOnBranch
	}
	h.f.emit(out, "Cloning "+req.URL)
	commit := req.Commit
	if commit == "" {
		commit = h.f.GitCommit
	}
	return agent.GitSyncResult{Commit: commit}, nil
}

func (h hostFake) GitLog(ctx context.Context, req agent.GitLogReq) (agent.GitLogResult, error) {
	if err := h.f.record(fmt.Sprintf("host.gitlog(%s,%s..%s)", req.Project, req.From, req.To), nil); err != nil {
		return agent.GitLogResult{}, err
	}
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	history := h.f.History[req.Project]
	from := slices.IndexFunc(history, func(c agent.GitCommit) bool { return c.Hash == req.From })
	to := slices.IndexFunc(history, func(c agent.GitCommit) bool { return c.Hash == req.To })
	if from < 0 || to < 0 {
		return agent.GitLogResult{}, agent.ErrUnknownCommit
	}
	res := agent.GitLogResult{Commits: []agent.GitCommit{}}
	for _, c := range history[min(to, from):from] {
		if req.Limit > 0 && len(res.Commits) == req.Limit {
			res.More = true
			break
		}
		res.Commits = append(res.Commits, c)
	}
	return res, nil
}

func (h hostFake) GitTracked(ctx context.Context, project, name string) ([]string, error) {
	if err := h.f.record(fmt.Sprintf("host.gittracked(%s,%s)", project, name), nil); err != nil {
		return nil, err
	}
	h.f.mu.Lock()
	hangs := h.f.GitTrackedHangs
	h.f.mu.Unlock()
	if hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	var out []string
	for _, p := range h.f.Tracked[project] {
		if path.Base(p) == name {
			out = append(out, p)
		}
	}
	return out, nil
}

func (h hostFake) GitRemoteHead(ctx context.Context, req agent.GitRemoteHeadReq) (string, error) {
	if err := h.f.record(fmt.Sprintf("host.gitremotehead(%s,%s)", req.URL, req.Branch), nil); err != nil {
		return "", err
	}
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	head, ok := h.f.RemoteHeads[req.URL+" "+req.Branch]
	if !ok {
		return "", agent.ErrBranchNotFound
	}
	return head, nil
}

func (d dockerFake) CopyVolume(ctx context.Context, from, to string, out agent.LogSink) error {
	if err := d.f.record(fmt.Sprintf("docker.copyvolume(%s,%s)", from, to), nil); err != nil {
		return err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	d.f.CopiedVolumes = append(d.f.CopiedVolumes, from+">"+to)
	return nil
}

func (d dockerFake) StartScratch(ctx context.Context, from string, memoryBytes int64) (string, error) {
	if err := d.f.record("docker.startscratch("+from+")", nil); err != nil {
		return "", err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	id := fmt.Sprintf("scratch-%d", len(d.f.Calls))
	d.f.Scratch[id] = from
	d.f.ScratchMemory[id] = memoryBytes
	return id, nil
}

func (d dockerFake) RemoveScratch(ctx context.Context, id string) error {
	if err := d.f.record("docker.removescratch("+id+")", nil); err != nil {
		return err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	if _, ok := d.f.Scratch[id]; !ok {
		return fmt.Errorf("%s is not a verify container", id)
	}
	delete(d.f.Scratch, id)
	return nil
}

func (d dockerFake) RemoveHelpers(ctx context.Context, before time.Time) ([]string, error) {
	if err := d.f.record("docker.removehelpers("+before.UTC().Format(time.RFC3339)+")", nil); err != nil {
		return nil, err
	}
	return nil, nil
}

func (d dockerFake) VolumeSizes(ctx context.Context) (map[string]int64, error) {
	if err := d.f.record("docker.volumesizes", nil); err != nil {
		return nil, err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	return maps.Clone(d.f.Volumes), nil
}

func (d dockerFake) FreeSpace(ctx context.Context) (uint64, error) {
	if err := d.f.record("docker.free", nil); err != nil {
		return 0, err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	return d.f.DockerFree, nil
}

// RegistryLogin records the login so a test can assert the host was
// authenticated before a pull, without ever holding a real credential.
func (d dockerFake) RegistryLogin(ctx context.Context, host, username, secret string) error {
	if err := d.f.record("docker.registry_login", nil); err != nil {
		return err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	if d.f.RegistryLogins == nil {
		d.f.RegistryLogins = map[string]string{}
	}
	d.f.RegistryLogins[host] = username
	return nil
}

// RegistryLogout forgets the login, so a test can assert a deleted credential
// no longer leaves its host signed in.
func (d dockerFake) RegistryLogout(ctx context.Context, host string) error {
	if err := d.f.record("docker.registry_logout", nil); err != nil {
		return err
	}
	d.f.mu.Lock()
	defer d.f.mu.Unlock()
	delete(d.f.RegistryLogins, host)
	return nil
}
