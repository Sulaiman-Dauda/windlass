package local

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/windlass-dev/windlass/internal/agent"
)

const (
	labelComposeProject = "com.docker.compose.project"
	labelComposeService = "com.docker.compose.service"
	labelComposeWorkDir = "com.docker.compose.project.working_dir"
	labelComposeHash    = "com.docker.compose.config-hash"
)

type dockerLocal struct{ l *Local }

// containerIPAddress picks the address reported for a container that is on
// several networks. The map has no order, and a macvlan or overlay address may
// not be reachable from the host, so the choice must be the same on every call:
// the project's default network (<project>_default) when it has an address,
// otherwise the address on the network with the smallest name.
func containerIPAddress(project string, networks map[string]*network.EndpointSettings) string {
	if nw := networks[project+"_default"]; nw != nil && nw.IPAddress.IsValid() {
		return nw.IPAddress.String()
	}
	names := make([]string, 0, len(networks))
	for name := range networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if nw := networks[name]; nw != nil && nw.IPAddress.IsValid() {
			return nw.IPAddress.String()
		}
	}
	return ""
}

func (d dockerLocal) ListContainers(ctx context.Context, filter agent.ContainerFilter) ([]agent.Container, error) {
	cli, err := d.l.docker()
	if err != nil {
		return nil, err
	}

	opts := client.ContainerListOptions{All: true}
	if filter.ComposeProject != "" {
		opts.Filters = make(client.Filters).Add("label", labelComposeProject+"="+filter.ComposeProject)
	}
	result, err := cli.ContainerList(ctx, opts)
	if err != nil {
		return nil, err
	}

	out := make([]agent.Container, 0, len(result.Items))
	for _, c := range result.Items {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		ac := agent.Container{
			ID:                c.ID,
			Name:              name,
			Image:             c.Image,
			State:             string(c.State),
			ComposeProject:    c.Labels[labelComposeProject],
			ComposeService:    c.Labels[labelComposeService],
			ComposeWorkingDir: c.Labels[labelComposeWorkDir],
			ConfigHash:        c.Labels[labelComposeHash],
			ImageID:           c.ImageID,
			CreatedAt:         time.Unix(c.Created, 0).UTC(),
		}
		for _, m := range c.Mounts {
			if m.Type == mount.TypeVolume && m.Name != "" && !anonymousVolume(m.Name) {
				ac.Volumes = append(ac.Volumes, m.Name)
			}
		}
		if c.NetworkSettings != nil {
			ac.IPAddress = containerIPAddress(ac.ComposeProject, c.NetworkSettings.Networks)
		}
		// Health and restart count need an inspect; keep the list cheap and
		// parse health from the human status when present.
		if i := strings.Index(c.Status, "(healthy)"); i >= 0 {
			ac.Health = "healthy"
		} else if strings.Contains(c.Status, "(unhealthy)") {
			ac.Health = "unhealthy"
		} else if strings.Contains(c.Status, "(health: starting)") {
			ac.Health = "starting"
		}
		out = append(out, ac)
	}
	return out, nil
}

func (d dockerLocal) Logs(ctx context.Context, containerID string, opts agent.LogOpts, out agent.LogSink) error {
	cli, err := d.l.docker()
	if err != nil {
		return err
	}

	inspectResult, err := cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}

	tail := "200"
	if opts.Tail > 0 {
		tail = fmt.Sprintf("%d", opts.Tail)
	}
	since := ""
	if !opts.Since.IsZero() {
		tail = "all"
		since = fmt.Sprintf("%d.%09d", opts.Since.Unix(), opts.Since.Nanosecond())
	}
	rc, err := cli.ContainerLogs(ctx, containerID, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     opts.Follow,
		Timestamps: true,
		Tail:       tail,
		Since:      since,
	})
	if err != nil {
		return err
	}
	defer rc.Close()

	emit := func(stream, text string) {
		at, text := splitLogTime(text)
		out(agent.LogLine{Stream: stream, Text: text, Time: at})
	}

	if inspectResult.Container.Config != nil && inspectResult.Container.Config.Tty {
		// TTY containers produce a raw stream.
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			emit("stdout", sc.Text())
		}
		return sc.Err()
	}

	// Non-TTY streams are multiplexed; demux into two line writers.
	stdout := &lineWriter{stream: "stdout", emit: emit}
	stderr := &lineWriter{stream: "stderr", emit: emit}
	_, err = stdcopy.StdCopy(stdout, stderr, rc)
	stdout.flush()
	stderr.flush()
	if ctx.Err() != nil {
		return nil // follow cancelled by caller
	}
	return err
}

// splitLogTime takes the timestamp Docker writes at the start of each line
// when asked for one. A line without it keeps its text and gets the time it
// was read, so nothing is dropped.
func splitLogTime(line string) (time.Time, string) {
	stamp, rest, ok := strings.Cut(line, " ")
	if !ok {
		stamp, rest = line, ""
	}
	if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
		return at.UTC(), rest
	}
	return time.Now().UTC(), line
}

// anonymousVolume reports a volume Docker named itself, for an image's
// VOLUME line or an unnamed mount: 64 hex characters. Compose names the
// volumes it declares project_name.
func anonymousVolume(name string) bool {
	if len(name) != 64 {
		return false
	}
	for _, r := range name {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// lineWriter splits a byte stream into lines for the LogSink.
type lineWriter struct {
	stream string
	emit   func(stream, text string)
	buf    []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			break
		}
		w.emit(w.stream, strings.TrimRight(string(w.buf[:i]), "\r"))
		w.buf = w.buf[i+1:]
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.emit(w.stream, string(w.buf))
		w.buf = nil
	}
}

// statsWorkers bounds how many stats reads run at once, so a large project
// does not open a connection per container to the socket proxy.
const statsWorkers = 8

func (d dockerLocal) Stats(ctx context.Context, containerIDs []string, withCPU bool) ([]agent.ContainerStats, error) {
	cli, err := d.l.docker()
	if err != nil {
		return nil, err
	}

	results := make([]*agent.ContainerStats, len(containerIDs))
	sem := make(chan struct{}, statsWorkers)
	var wg sync.WaitGroup
	for i, id := range containerIDs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = readStats(ctx, cli, id, withCPU)
		}()
	}
	wg.Wait()

	out := make([]agent.ContainerStats, 0, len(containerIDs))
	for _, r := range results {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, nil
}

// readStats returns nil when the container has gone between list and read.
func readStats(ctx context.Context, cli *client.Client, id string, withCPU bool) *agent.ContainerStats {
	resp, err := cli.ContainerStats(ctx, id, client.ContainerStatsOptions{
		Stream: false, IncludePreviousSample: withCPU,
	})
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var s container.StatsResponse
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return nil
	}

	stat := agent.ContainerStats{
		ContainerID: id,
		MemoryBytes: memoryInUse(s.MemoryStats),
		MemoryLimit: s.MemoryStats.Limit,
	}
	if withCPU {
		// CPU percent relative to the previous sample the daemon includes.
		cpuDelta := float64(s.CPUStats.CPUUsage.TotalUsage) - float64(s.PreCPUStats.CPUUsage.TotalUsage)
		sysDelta := float64(s.CPUStats.SystemUsage) - float64(s.PreCPUStats.SystemUsage)
		if sysDelta > 0 && cpuDelta >= 0 {
			online := float64(s.CPUStats.OnlineCPUs)
			if online == 0 {
				online = float64(len(s.CPUStats.CPUUsage.PercpuUsage))
			}
			stat.CPUPercent = cpuDelta / sysDelta * online * 100
		}
	}
	for _, nw := range s.Networks {
		stat.NetRxBytes += nw.RxBytes
		stat.NetTxBytes += nw.TxBytes
	}
	return &stat
}

// memoryInUse matches what docker stats shows: usage less the reclaimable
// page cache (inactive_file on cgroup v2, total_inactive_file on v1).
func memoryInUse(m container.MemoryStats) uint64 {
	cache, ok := m.Stats["inactive_file"]
	if !ok {
		cache = m.Stats["total_inactive_file"]
	}
	if cache < m.Usage {
		return m.Usage - cache
	}
	return m.Usage
}

func (d dockerLocal) ImageTag(ctx context.Context, source, target string) error {
	cli, err := d.l.docker()
	if err != nil {
		return err
	}
	_, err = cli.ImageTag(ctx, client.ImageTagOptions{Source: source, Target: target})
	return err
}

func (d dockerLocal) ImageDigest(ctx context.Context, ref string) (string, error) {
	cli, err := d.l.docker()
	if err != nil {
		return "", err
	}
	inspect, err := cli.ImageInspect(ctx, ref)
	if err != nil {
		return "", err
	}
	// Prefer the registry digest; fall back to the local content ID.
	for _, rd := range inspect.RepoDigests {
		if i := strings.Index(rd, "@"); i >= 0 {
			return rd[i+1:], nil
		}
	}
	return inspect.ID, nil
}

func (d dockerLocal) ImageID(ctx context.Context, ref string) (string, error) {
	cli, err := d.l.docker()
	if err != nil {
		return "", err
	}
	inspect, err := cli.ImageInspect(ctx, ref)
	if err != nil {
		return "", err
	}
	return inspect.ID, nil
}

func (d dockerLocal) DiskUsage(ctx context.Context) (agent.DiskUsage, error) {
	cli, err := d.l.docker()
	if err != nil {
		return agent.DiskUsage{}, err
	}
	// Verbose for the volume names: a buildx builder's state volume is
	// build cache, not application data.
	du, err := cli.DiskUsage(ctx, client.DiskUsageOptions{
		Containers: true, Images: true, Volumes: true, BuildCache: true, Verbose: true,
	})
	if err != nil {
		return agent.DiskUsage{}, err
	}
	usage := agent.DiskUsage{
		Images: agent.DiskUsageKind{Count: du.Images.TotalCount, ActiveCount: du.Images.ActiveCount,
			Bytes: du.Images.TotalSize, ReclaimableBytes: du.Images.Reclaimable},
		Containers: agent.DiskUsageKind{Count: du.Containers.TotalCount, ActiveCount: du.Containers.ActiveCount,
			Bytes: du.Containers.TotalSize, ReclaimableBytes: du.Containers.Reclaimable},
		Volumes: agent.DiskUsageKind{Count: du.Volumes.TotalCount, ActiveCount: du.Volumes.ActiveCount,
			Bytes: du.Volumes.TotalSize, ReclaimableBytes: du.Volumes.Reclaimable},
		BuildCache: agent.DiskUsageKind{Count: du.BuildCache.TotalCount, ActiveCount: du.BuildCache.ActiveCount,
			Bytes: du.BuildCache.TotalSize, ReclaimableBytes: du.BuildCache.Reclaimable},
	}
	for _, v := range du.Volumes.Items {
		if !builderStateVolume(v.Name) || v.UsageData == nil || v.UsageData.Size < 0 {
			continue
		}
		size, inUse := v.UsageData.Size, v.UsageData.RefCount > 0
		usage.Volumes.Count--
		usage.Volumes.Bytes -= size
		if inUse {
			usage.Volumes.ActiveCount--
		} else {
			usage.Volumes.ReclaimableBytes -= size
		}
		usage.BuildCache.Bytes += size
	}
	return usage, nil
}

// builderStateVolume reports whether a volume holds a buildx BuildKit
// container's state, named buildx_buildkit_<node>_state by buildx.
func builderStateVolume(name string) bool {
	return strings.HasPrefix(name, builderPrefix) && strings.HasSuffix(name, "_state")
}

// builderPrefix starts the name of every container and state volume buildx
// creates for a docker-container builder.
const builderPrefix = "buildx_buildkit_"

func (d dockerLocal) ImageDiskUsage(ctx context.Context) (agent.ImageDiskUsage, error) {
	cli, err := d.l.docker()
	if err != nil {
		return agent.ImageDiskUsage{}, err
	}
	usage, err := cli.DiskUsage(ctx, client.DiskUsageOptions{})
	if err != nil {
		return agent.ImageDiskUsage{}, err
	}
	return agent.ImageDiskUsage{TotalCount: usage.Images.TotalCount,
		ActiveCount: usage.Images.ActiveCount, TotalBytes: usage.Images.TotalSize,
		ReclaimableBytes: usage.Images.Reclaimable}, nil
}

func (d dockerLocal) PruneImages(ctx context.Context, req agent.ImagePruneReq) (agent.ImagePruneResult, error) {
	cli, err := d.l.docker()
	if err != nil {
		return agent.ImagePruneResult{}, err
	}
	// From API 1.52 (Docker 29) /system/df lists the images only when asked
	// for verbose output. Without it the loop below saw no images and the
	// clean-up removed nothing, reporting 0 and no error.
	usage, err := cli.DiskUsage(ctx, client.DiskUsageOptions{Images: true, Verbose: true})
	if err != nil {
		return agent.ImagePruneResult{}, err
	}
	if usage.Images.TotalCount > 0 && len(usage.Images.Items) == 0 {
		return agent.ImagePruneResult{}, fmt.Errorf("docker reported %d images but listed none", usage.Images.TotalCount)
	}
	protected := make(map[string]bool, len(req.ProtectedDigests))
	for _, digest := range req.ProtectedDigests {
		protected[digest] = true
	}
	cutoff := time.Now().Add(-time.Duration(req.OlderThanSeconds) * time.Second).Unix()
	var result agent.ImagePruneResult
	for _, image := range usage.Images.Items {
		if image.Containers != 0 || (req.OlderThanSeconds > 0 && image.Created > cutoff) {
			continue
		}
		keep := protected[image.ID]
		for _, digest := range image.RepoDigests {
			if protected[digest] || protected[digest[strings.LastIndex(digest, "@")+1:]] {
				keep = true
			}
		}
		if keep {
			continue
		}
		// An image under two or more tags is refused without Force. It
		// reaches here only with no container, so Force removes the tags
		// and nothing that runs.
		opts := client.ImageRemoveOptions{PruneChildren: true, Force: len(image.RepoTags) > 1}
		if _, err := cli.ImageRemove(ctx, image.ID, opts); err != nil {
			// Usually a race with a deployment or an image another tag
			// still needs; the image stays. Counted, so a run that removed
			// nothing says why.
			result.Failed++
			result.Errors = addError(result.Errors, fmt.Sprintf("%s: %v", shortID(image.ID), err))
			continue
		}
		result.Deleted++
		result.ReclaimedBytes += image.Size
	}
	return result, nil
}

// maxErrors caps the reasons a clean-up keeps; the count says the rest.
const maxErrors = 5

func addError(errs []string, msg string) []string {
	if len(errs) >= maxErrors {
		return errs
	}
	return append(errs, msg)
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func (d dockerLocal) PruneBuildCache(ctx context.Context, keepBytes int64) (agent.BuildCachePruneResult, error) {
	if keepBytes < 0 {
		return agent.BuildCachePruneResult{}, fmt.Errorf("build cache limit must not be negative")
	}
	cli, err := d.l.docker()
	if err != nil {
		return agent.BuildCachePruneResult{}, err
	}
	var result agent.BuildCachePruneResult
	// Docker's own builder: what builds use when the daemon's /grpc
	// endpoint is reachable, and the legacy builder's cache.
	report, err := cli.BuildCachePrune(ctx, client.BuildCachePruneOptions{ReservedSpace: keepBytes})
	if err != nil {
		result.Errors = addError(result.Errors, "docker build cache: "+err.Error())
	} else {
		result.ReclaimedBytes += int64(report.Report.SpaceReclaimed) //nolint:gosec // G115: bytes freed fit in int64
	}

	// The builder Compose uses. Only worth a buildx run when a BuildKit
	// container is up: buildx reports a missing one as an error, and a
	// stopped one holds its cache until it is started for the next build.
	// Either way the cache still counts in DiskUsage, so say why it stayed.
	builders, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("name", builderPrefix),
	})
	if err != nil {
		result.Errors = addError(result.Errors, "list buildx builders: "+err.Error())
		return result, nil
	}
	running := 0
	for _, c := range builders.Items {
		name := builderPrefix
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		if !strings.HasPrefix(name, builderPrefix) {
			continue // the name filter matches anywhere in the name
		}
		if c.State != "running" {
			result.Errors = addError(result.Errors, name+" is stopped, so its build cache was not trimmed; the next build starts it")
			continue
		}
		running++
	}
	if running == 0 {
		return result, nil
	}
	if running > 1 {
		result.Errors = addError(result.Errors, fmt.Sprintf("%d BuildKit builders are running; buildx trims only the current one", running))
	}
	// The same docker binary and environment as `docker compose build`, so
	// buildx picks the builder Compose picks. --keep-storage rather than
	// --reserved-space: older buildx releases know only the first, newer
	// ones keep it as an alias.
	cmd := exec.CommandContext(ctx, d.l.cfg.DockerBin, "buildx", "prune", "--force", //nolint:gosec // G204: fixed arguments and a number
		"--keep-storage", strconv.FormatInt(keepBytes, 10))
	output, err := cmd.CombinedOutput()
	if err != nil {
		result.Errors = addError(result.Errors, fmt.Sprintf("docker buildx prune: %v: %s", err, lastLine(string(output))))
		return result, nil
	}
	freed, ok := buildxTotal(string(output))
	if !ok {
		result.Errors = addError(result.Errors, "docker buildx prune: no total in its output: "+lastLine(string(output)))
		return result, nil
	}
	result.ReclaimedBytes += freed
	return result, nil
}

// buildxTotal reads the "Total:" line buildx prune ends with. buildx writes
// sizes with go-units HumanSize: decimal units, three significant figures.
func buildxTotal(output string) (int64, bool) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		rest, found := strings.CutPrefix(strings.TrimSpace(lines[i]), "Total:")
		if !found {
			continue
		}
		return parseHumanSize(strings.TrimSpace(rest))
	}
	return 0, false
}

func parseHumanSize(s string) (int64, bool) {
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	if i <= 0 {
		return 0, false
	}
	n, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, false
	}
	units := map[string]float64{"B": 1, "kB": 1e3, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12, "PB": 1e15}
	mult, ok := units[strings.TrimSpace(s[i:])]
	if !ok {
		return 0, false
	}
	return int64(n * mult), true
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		s = s[i+1:]
	}
	const limit = 240
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return s
}

func (d dockerLocal) Events(ctx context.Context, out func(agent.DockerEvent)) error {
	cli, err := d.l.docker()
	if err != nil {
		return err
	}
	result := cli.Events(ctx, client.EventsListOptions{
		Filters: make(client.Filters).Add("type", "container"),
	})
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-result.Err:
			return err
		case m := <-result.Messages:
			out(agent.DockerEvent{
				Type:   string(m.Type),
				Action: string(m.Action),
				ID:     m.Actor.ID,
				Name:   m.Actor.Attributes["name"],
				Time:   time.Unix(m.Time, 0).UTC(),

				Project:  m.Actor.Attributes["com.docker.compose.project"],
				Service:  m.Actor.Attributes["com.docker.compose.service"],
				ExitCode: m.Actor.Attributes["exitCode"],
			})
		}
	}
}

// RegistryLogin authenticates the host to a container registry.
//
// Deliberately the `docker login` CLI rather than the SDK's registry login.
// The SDK call only checks the credential against the registry; it does not
// write the host's Docker config. Compose shells out to the same CLI, so this
// is what makes `docker compose pull` work, and it keeps working with Windlass
// stopped, which is the promise in docs/life-without-the-panel.md.
//
// The secret goes in on stdin. As an argument it would sit in the process list
// for anybody with an account on the box to read.
func (d dockerLocal) RegistryLogin(ctx context.Context, host, username, secret string) error {
	if strings.TrimSpace(host) == "" || strings.TrimSpace(username) == "" || secret == "" {
		return fmt.Errorf("registry host, username and secret are all required")
	}
	// A host is a registry name, never a flag. Without this a value beginning
	// "--" would be read by docker as an option.
	if strings.HasPrefix(host, "-") || strings.HasPrefix(username, "-") {
		return fmt.Errorf("invalid registry host or username")
	}

	cmd := exec.CommandContext(ctx, d.l.cfg.DockerBin,
		"login", host, "--username", username, "--password-stdin")
	cmd.Stdin = strings.NewReader(secret)
	output, err := cmd.CombinedOutput()
	if err != nil {
		// The daemon's own words are the useful part. "exit status 1" tells
		// whoever is reading the deployment log nothing at all.
		return fmt.Errorf("docker login %s: %w: %s",
			host, err, strings.TrimSpace(string(output)))
	}
	return nil
}

// RegistryLogout removes the host's login from the host's Docker config, so a
// deleted credential stops being used by a plain `docker compose pull`.
func (d dockerLocal) RegistryLogout(ctx context.Context, host string) error {
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf("registry host is required")
	}
	if strings.HasPrefix(host, "-") {
		return fmt.Errorf("invalid registry host")
	}
	// `docker login docker.io` stores the login under Docker Hub's index URL,
	// which `docker logout docker.io` does not reach; a bare `docker logout` does.
	// Other Hub names (index.docker.io, registry-1.docker.io) are stored under
	// the name itself, so only docker.io needs the bare form, and running it for
	// the others would sign out a separate docker.io credential.
	argSets := [][]string{{"logout", host}}
	if isDockerHubDefault(host) {
		argSets = [][]string{{"logout"}, {"logout", host}}
	}
	for _, args := range argSets {
		if err := d.runDockerLogout(ctx, host, args); err != nil {
			return err
		}
	}
	// Docker can exit 0 with the token still stored (a credential helper that
	// failed to erase), so the config is the proof, not the exit code. Only the
	// keys the logout above targets are checked: a key Docker cannot erase for
	// this host, such as one an operator saved by hand with a path, would
	// otherwise refuse the delete on every retry.
	if still, err := storedLogin(host); err != nil {
		return fmt.Errorf("docker logout %s: could not read the Docker config to check: %w", host, err)
	} else if still {
		return fmt.Errorf("docker logout %s: the login is still stored in the Docker config", host)
	}
	return nil
}

// runDockerLogout runs one `docker logout` with args and fails on a non-zero exit
// or on Docker reporting that it could not erase the stored credentials.
func (d dockerLocal) runDockerLogout(ctx context.Context, host string, args []string) error {
	// #nosec G204 -- host is passed as one argv (no shell), and option-like
	// hosts are rejected by RegistryLogout before this is called.
	cmd := exec.CommandContext(ctx, d.l.cfg.DockerBin, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker logout %s: %w: %s",
			host, err, strings.TrimSpace(string(output)))
	}
	if strings.Contains(string(output), "WARNING: could not erase credentials") {
		return fmt.Errorf("docker logout %s: credentials could not be erased: %s",
			host, strings.TrimSpace(string(output)))
	}
	return nil
}

// dockerHubIndex is the key `docker login` uses for Docker Hub.
const dockerHubIndex = "https://index.docker.io/v1/"

// isDockerHubDefault is true for docker.io, the Hub name `docker login` stores
// under its index URL.
func isDockerHubDefault(host string) bool {
	return strings.EqualFold(strings.TrimSpace(host), "docker.io")
}

// logoutKeys are the Docker config keys `docker logout host` erases: the host
// as given and its bare name with and without a scheme, plus the index URL
// for docker.io, which the bare logout erases.
func logoutKeys(host string) []string {
	name := strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	if i := strings.IndexByte(name, '/'); i >= 0 {
		name = name[:i]
	}
	keys := []string{host, name, "http://" + name, "https://" + name}
	if isDockerHubDefault(host) {
		keys = append(keys, dockerHubIndex)
	}
	return keys
}

// dockerConfigDir is the directory the Docker CLI reads its config from:
// $DOCKER_CONFIG, or .docker in the home directory, which falls back to the
// account's passwd entry when HOME is unset, as the CLI's does.
func dockerConfigDir() (string, error) {
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		return dir, nil
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		u, err := user.Current()
		if err != nil {
			return "", err
		}
		home = u.HomeDir
	}
	return filepath.Join(home, ".docker"), nil
}

// storedLogin reports whether the Docker config still holds a login for host
// under a key `docker logout host` erases. The config is
// $DOCKER_CONFIG/config.json, or ~/.docker/config.json, with the home
// directory found the way the Docker CLI finds it.
func storedLogin(host string) (bool, error) {
	dir, err := dockerConfigDir()
	if err != nil {
		return false, err
	}
	// #nosec G304 G703 -- the path is $DOCKER_CONFIG or ~/.docker plus a fixed config.json name,
	// set by the agent's own environment; no network or request input reaches it.
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var cfg struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return false, err
	}
	for _, key := range logoutKeys(host) {
		if _, ok := cfg.Auths[key]; ok {
			return true, nil
		}
	}
	return false, nil
}

// copyHelperImage runs CopyVolume. It is pinned by digest so the copy is the
// same on every host and a retagged image cannot change what runs with both
// volumes mounted.
const copyHelperImage = "busybox:1.37.0@sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e"

func (d dockerLocal) CopyVolume(ctx context.Context, from, to string, out agent.LogSink) error {
	cli, err := d.l.docker()
	if err != nil {
		return err
	}
	// Mounting a volume that does not exist creates it, so check both first
	// rather than leave a stray empty volume behind.
	for _, name := range []string{from, to} {
		if _, err := cli.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); err != nil {
			return fmt.Errorf("volume %s: %w", name, err)
		}
	}
	if err := ensureHelperImage(ctx, cli); err != nil {
		return err
	}
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:  copyHelperImage,
			Cmd:    []string{"cp", "-a", "/from/.", "/to/"},
			Labels: map[string]string{"windlass.helper": "copy-volume"},
		},
		HostConfig: &container.HostConfig{
			NetworkMode: "none",
			Mounts: []mount.Mount{
				{Type: mount.TypeVolume, Source: from, Target: "/from", ReadOnly: true},
				{Type: mount.TypeVolume, Source: to, Target: "/to"},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("create copy helper: %w", err)
	}
	defer func() {
		// The caller's context may be what ended the copy; the helper still
		// has to go.
		rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = cli.ContainerRemove(rm, created.ID, client.ContainerRemoveOptions{Force: true})
	}()
	wait := cli.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start copy helper: %w", err)
	}
	var code int64
	select {
	case res := <-wait.Result:
		code = res.StatusCode
	case err := <-wait.Error:
		return fmt.Errorf("copy volume %s: %w", from, err)
	}
	if code != 0 {
		_ = d.Logs(ctx, created.ID, agent.LogOpts{Tail: 20}, out)
		return fmt.Errorf("copy volume %s: exit status %d", from, code)
	}
	return nil
}

func (d dockerLocal) VolumeSizes(ctx context.Context) (map[string]int64, error) {
	cli, err := d.l.docker()
	if err != nil {
		return nil, err
	}
	du, err := cli.DiskUsage(ctx, client.DiskUsageOptions{Volumes: true, Verbose: true})
	if err != nil {
		return nil, err
	}
	sizes := map[string]int64{}
	for _, v := range du.Volumes.Items {
		if v.UsageData != nil && v.UsageData.Size >= 0 {
			sizes[v.Name] = v.UsageData.Size
		}
	}
	return sizes, nil
}

func (d dockerLocal) FreeSpace(ctx context.Context) (uint64, error) {
	cli, err := d.l.docker()
	if err != nil {
		return 0, err
	}
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return 0, err
	}
	if info.Info.DockerRootDir == "" {
		return 0, errors.New("docker did not report its root directory")
	}
	return freeBytes(info.Info.DockerRootDir)
}
