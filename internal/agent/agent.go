// Package agent defines the privileged-operation boundary of Windlass.
//
// Every interaction with Docker, Docker Compose, Caddy, the project
// filesystem, or a shell goes through the Agent interface. Services never
// import the Docker SDK or touch privileged paths directly (enforced by
// depguard). The in-process implementation lives in agent/local; because
// every method takes a context, exchanges only serializable types, and
// expresses streaming as typed events, the same interface can later be
// served by a separate node-agent binary over mTLS/gRPC without any change
// to the packages above it.
package agent

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// projectNameRe constrains names to what is safe as a directory name AND a
// compose project name.
var projectNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidProjectName reports whether name is acceptable for a project. Every
// Agent implementation enforces this; services validate it up front too.
func ValidProjectName(name string) bool {
	return projectNameRe.MatchString(name)
}

// SkippedProject is a directory in the projects root that looks like a
// Compose project but is not discovered, with the reason in words a person
// can act on.
type SkippedProject struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// SkipReason says why the directory name is not discovered as a project,
// where has reports whether a file exists in it. It returns "" when the
// directory is discovered or holds no Compose file at all. Both agents use
// it so the rule lives in one place.
func SkipReason(name string, has func(file string) bool) string {
	if len(name) > 0 && name[0] == '.' {
		return ""
	}
	project := has("compose.yaml") || has("compose.yml")
	legacy := ""
	for _, f := range []string{"docker-compose.yml", "docker-compose.yaml"} {
		if has(f) {
			legacy = f
			break
		}
	}
	switch {
	case !project && legacy == "":
		return ""
	case !ValidProjectName(name):
		return "the name is not a valid project name: rename the directory to lowercase " +
			"letters, digits, - and _, starting with a letter or digit"
	case !project:
		return "it has " + legacy + " but no compose.yaml: rename the file to compose.yaml " +
			"and scan again"
	}
	return ""
}

type Agent interface {
	Compose() ComposeAgent
	Docker() DockerAgent
	Proxy() ProxyAgent
	FS() FSAgent
	Exec() ExecAgent
	Host() HostAgent

	// Ping reports node capabilities and component availability so features
	// can degrade gracefully (e.g. Caddy missing → warn, don't fail).
	Ping(ctx context.Context) (NodeInfo, error)
}

type NodeInfo struct {
	Hostname       string `json:"hostname"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	DockerVersion  string `json:"docker_version"`  // empty if unavailable
	ComposeVersion string `json:"compose_version"` // empty if unavailable
	CaddyVersion   string `json:"caddy_version"`   // empty if unavailable
}

// LogLine is one line of output from a long-running operation. LogSink
// callbacks receive lines as they happen; over a future wire transport this
// becomes a server-streaming RPC.
type LogLine struct {
	Stream string `json:"stream"` // "stdout" | "stderr"
	Text   string `json:"text"`
	// Time is when the line was written: Docker's timestamp for container
	// logs, the time it was read for command output.
	Time time.Time `json:"time"`
}

type LogSink func(LogLine)

// ---------------------------------------------------------------------------
// Compose

// ComposeAgent runs Docker Compose operations for a project. Project names
// map 1:1 to directories under the projects root and to compose project
// names; the compose CLI is the execution engine so behavior is identical to
// what a user gets running the same commands by hand.
type ComposeAgent interface {
	Up(ctx context.Context, req ComposeUpReq, out LogSink) error
	Down(ctx context.Context, project string, removeVolumes bool, out LogSink) error
	Stop(ctx context.Context, project string, out LogSink) error
	Restart(ctx context.Context, project string, out LogSink) error
	Pull(ctx context.Context, project string, out LogSink) error
	Build(ctx context.Context, project string, out LogSink) error
	// PS reports service status via `compose ps --format json`.
	PS(ctx context.Context, project string) ([]ServiceStatus, error)
	// Config validates and resolves the project via `compose config`,
	// returning the fully-resolved model (for image refs, ports, volumes).
	Config(ctx context.Context, project string) (ResolvedConfig, error)
	// ConfigHashes runs `compose config --hash '*'` with the project's own
	// files and then extraFiles, the way Up layers them. Each service maps to
	// the hash Compose puts in a container's com.docker.compose.config-hash
	// label, so a container whose label differs runs a configuration the
	// files no longer describe.
	ConfigHashes(ctx context.Context, project string, extraFiles []string) (map[string]string, error)
	// UnmatchedHashes lists the services whose ConfigHashes value cannot
	// match their container's label on the installed Compose. From v2.22.0
	// until v5.5.0, `config --hash` leaves env_file out while `up` hashes the
	// service with it merged (docker/compose#14001), so every service with an
	// env_file reads as changed. On other versions, or a Compose too old to
	// list env files (before v2.35.0), it returns none.
	UnmatchedHashes(ctx context.Context, project string, extraFiles []string) (map[string]bool, error)
	// Create runs `compose create`, which makes the project's network,
	// volumes and containers without starting anything. A staging seed uses
	// it so the volumes exist, labelled as Compose's own, before data is
	// copied into them.
	Create(ctx context.Context, project string, out LogSink) error
}

type ComposeUpReq struct {
	Project string `json:"project"`
	// ExtraFiles are additional compose files layered after compose.yaml,
	// e.g. compose.rollback.yaml for digest-pinned rollbacks.
	ExtraFiles    []string `json:"extra_files,omitempty"`
	RemoveOrphans bool     `json:"remove_orphans"`
	// Services limits the up to these services; empty means all of them.
	Services []string `json:"services,omitempty"`
	// NoDeps starts only the named services, not what they depend on.
	NoDeps bool `json:"no_deps,omitempty"`
}

type ServiceStatus struct {
	Service        string        `json:"service"`
	Name           string        `json:"name"` // container name
	State          string        `json:"state"`
	Health         string        `json:"health"` // "", "starting", "healthy", "unhealthy"
	ExitCode       int           `json:"exit_code"`
	Image          string        `json:"image"`
	PublishedPorts []PortBinding `json:"published_ports,omitempty"`
	MemoryLimit    int64         `json:"memory_limit,omitempty"`
	CPULimit       float64       `json:"cpu_limit,omitempty"`
	// ContainerPorts are the ports compose.yaml declares for the service,
	// so a domain form can offer them instead of guessing.
	ContainerPorts []int `json:"container_ports,omitempty"`
	// MemoryBytes is the container's memory in use, as docker stats shows
	// it. Set only when the caller asks for stats and the container runs.
	MemoryBytes uint64 `json:"memory_bytes,omitempty"`
}

type PortBinding struct {
	HostPort      int    `json:"host_port"`
	ContainerPort int    `json:"container_port"`
	Protocol      string `json:"protocol"`
}

type ResolvedConfig struct {
	Services     map[string]ResolvedService `json:"services"`
	HealthChecks []ApplicationHealthCheck   `json:"health_checks,omitempty"`
	// Volumes and Networks are the top-level declarations, keyed by the
	// name the compose file uses.
	Volumes  map[string]ResolvedVolume  `json:"volumes,omitempty"`
	Networks map[string]ResolvedNetwork `json:"networks,omitempty"`
	// WorkingDir is the project directory on the node. Bind mounts inside it
	// belong to the project; anything outside it is shared with the host.
	WorkingDir string `json:"working_dir,omitempty"`
	// Files are the compose files Compose loaded, as it names them: from
	// COMPOSE_FILE, or the project file and its override. Relative ones
	// are relative to WorkingDir.
	Files []string `json:"-"`
}

// HostBind reports whether m binds a host path outside the project
// directory: a path the project shares with the rest of the host. With no
// WorkingDir every bind counts.
func (c ResolvedConfig) HostBind(m Mount) bool {
	if m.Type != "bind" {
		return false
	}
	if c.WorkingDir == "" || m.Source == "" {
		return true
	}
	dir, path := filepath.Clean(c.WorkingDir), filepath.Clean(m.Source)
	return path != dir && !strings.HasPrefix(path, dir+string(filepath.Separator))
}

// ResolvedVolume is a top-level volume. Name is the Docker volume name:
// "<project>_<key>" unless the file sets name:, in which case two projects
// using the file share the one volume.
type ResolvedVolume struct {
	Name     string `json:"name"`
	External bool   `json:"external,omitempty"`
}

type ResolvedNetwork struct {
	Name     string `json:"name"`
	External bool   `json:"external,omitempty"`
	// Internal is internal: true, a network with no route out of the host.
	Internal bool `json:"internal,omitempty"`
}

// Mount is one entry of a service's volumes. Source is the volume key for
// a named volume, an absolute path for a bind, and empty for an anonymous
// volume or tmpfs.
type Mount struct {
	Type     string `json:"type"` // "volume" | "bind" | "tmpfs" | ...
	Source   string `json:"source,omitempty"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// PublishedPort is a port the service binds on the host.
type PublishedPort struct {
	HostIP    string `json:"host_ip,omitempty"`
	Published string `json:"published"`
	Target    int    `json:"target"`
}

type ApplicationHealthCheck struct {
	Service          string `json:"service"`
	URL              string `json:"url"`
	ExpectedStatus   int    `json:"expected_status"`
	Contains         string `json:"contains,omitempty"`
	StabilitySeconds int    `json:"stability_seconds"`
}

type ResolvedService struct {
	Image          string  `json:"image"`
	Build          bool    `json:"build"` // service has a build context
	ContainerPorts []int   `json:"container_ports,omitempty"`
	MemoryLimit    int64   `json:"memory_limit,omitempty"`
	CPULimit       float64 `json:"cpu_limit,omitempty"`

	ContainerName  string          `json:"container_name,omitempty"`
	PublishedPorts []PublishedPort `json:"published_ports,omitempty"`
	NetworkMode    string          `json:"network_mode,omitempty"`
	// Networks are the keys of the top-level networks the service joins.
	Networks []string `json:"networks,omitempty"`
	Mounts   []Mount  `json:"mounts,omitempty"`
	// Environment is what the container gets, env_file values included. It
	// holds secrets, so it is never encoded.
	Environment map[string]string `json:"-"`

	// The settings below give a container more of the host than Docker's
	// defaults. The compose policy check reads them.
	Privileged bool     `json:"privileged,omitempty"`
	CapAdd     []string `json:"cap_add,omitempty"`
	// Devices are the host paths of the devices the service is given.
	Devices     []string `json:"devices,omitempty"`
	Pid         string   `json:"pid,omitempty"`
	Ipc         string   `json:"ipc,omitempty"`
	UsernsMode  string   `json:"userns_mode,omitempty"`
	SecurityOpt []string `json:"security_opt,omitempty"`
	// RandomPorts are ports published on a host port Docker picks, as a
	// ports entry with only the container port does. PublishedPorts leaves
	// them out.
	RandomPorts []PublishedPort `json:"random_ports,omitempty"`
	// BuildArgs are the build's args after interpolation. They can hold
	// secrets, so they are never encoded.
	BuildArgs map[string]string `json:"-"`
}

// ---------------------------------------------------------------------------
// Docker

type DockerAgent interface {
	ListContainers(ctx context.Context, filter ContainerFilter) ([]Container, error)
	// Logs streams container output; follow=false returns the tail and ends.
	Logs(ctx context.Context, containerID string, opts LogOpts, out LogSink) error
	// Stats reads one sample per container, in parallel. withCPU makes the
	// daemon take a second sample a second later so CPUPercent is set;
	// without it the read returns at once and CPUPercent is 0. A container
	// that has gone away is left out rather than failing the call.
	Stats(ctx context.Context, containerIDs []string, withCPU bool) ([]ContainerStats, error)
	// ImageTag applies a tag to an existing image (rollback bookkeeping).
	ImageTag(ctx context.Context, source, target string) error
	// ImageDigest resolves an image reference to its content digest.
	ImageDigest(ctx context.Context, ref string) (string, error)
	ImageDiskUsage(ctx context.Context) (ImageDiskUsage, error)
	PruneImages(ctx context.Context, req ImagePruneReq) (ImagePruneResult, error)
	// PruneBuildCache trims unused build cache until at most keepBytes is
	// left, in Docker's own builder and in the builder Compose builds with.
	// Behind the installer's socket proxy that is a buildx_buildkit_default
	// container: the proxy refuses Docker's /grpc endpoint, so buildx falls
	// back to running BuildKit in a container, out of reach of Docker's own
	// build prune.
	PruneBuildCache(ctx context.Context, keepBytes int64) (BuildCachePruneResult, error)
	// Events streams Docker daemon events (health, restarts) until ctx ends.
	Events(ctx context.Context, out func(DockerEvent)) error
	// RegistryLogin authenticates the host to a container registry.
	//
	// A real `docker login`, so the credential lands in the host's Docker
	// config and a plain `docker compose pull` works with Windlass stopped.
	// Holding it only inside the panel would make the panel load-bearing for
	// the application runtime, which is the one thing it promises not to be.
	RegistryLogin(ctx context.Context, host, username, secret string) error
	// RegistryLogout removes the host's login from the host's Docker config,
	// the reverse of RegistryLogin. Running containers are not affected; the
	// next pull from that registry will need a new credential.
	RegistryLogout(ctx context.Context, host string) error
	// CopyVolume copies every file of volume from into volume to, keeping
	// ownership and modes, in a short-lived helper container with no
	// network that mounts from read-only. Both volumes must exist.
	CopyVolume(ctx context.Context, from, to string, out LogSink) error
	// StartScratch starts a throwaway copy of the container from: the same
	// image, environment, entrypoint, command and user, with no network, no
	// mounts but the image's own anonymous volumes, and memoryBytes of
	// memory. It never changes from. The caller removes the copy with
	// RemoveScratch; copies a crash left behind for over six hours are
	// removed by the next StartScratch.
	StartScratch(ctx context.Context, from string, memoryBytes int64) (string, error)
	// RemoveScratch force-removes a container StartScratch made, with its
	// anonymous volumes. It refuses any other container.
	RemoveScratch(ctx context.Context, id string) error
	// RemoveHelpers force-removes the helper and scratch containers made
	// before a time, running or not, with a scratch's anonymous volumes. It
	// touches only containers Windlass labelled as its own, and returns the
	// names of those it removed even when some could not be.
	RemoveHelpers(ctx context.Context, before time.Time) ([]string, error)
	// VolumeSizes reports the size in bytes of each volume Docker knows,
	// keyed by volume name. A size Docker cannot tell is left out.
	VolumeSizes(ctx context.Context) (map[string]int64, error)
	// FreeSpace reports the bytes free where Docker keeps its volumes.
	FreeSpace(ctx context.Context) (uint64, error)
	// DiskUsage reports what Docker holds on disk, split by kind, in one
	// call to the daemon. Volume sizes make it slow on a big host, so
	// callers cache it.
	DiskUsage(ctx context.Context) (DiskUsage, error)
	// ImageID resolves an image reference to the local image ID, the value
	// a container created from it reports. A reference with no local image
	// is an error.
	ImageID(ctx context.Context, ref string) (string, error)
	// HubTags lists the tags of a public Docker Hub repository, given as
	// namespace/name ("library/nginx"), most recently pushed first. A
	// non-empty contains keeps only tags with that text in them. It reads at
	// most a few hundred tags. A repository Docker Hub does not serve
	// publicly is an error.
	HubTags(ctx context.Context, repository, contains string) ([]string, error)
}

// DiskUsage is Docker's disk use by kind. Reclaimable is what Docker counts
// as unused: images no container uses, stopped containers, volumes no
// container mounts, and build cache not in use.
//
// BuildCache includes the state volume of any buildx BuildKit container,
// which Docker itself counts as a volume and reports a build cache of 0
// for. Those volumes are taken out of Volumes so nothing counts twice.
// Docker cannot say how much of such a volume is reclaimable, so its bytes
// add to Bytes only.
type DiskUsage struct {
	Images     DiskUsageKind `json:"images"`
	Containers DiskUsageKind `json:"containers"`
	Volumes    DiskUsageKind `json:"volumes"`
	BuildCache DiskUsageKind `json:"build_cache"`
}

type DiskUsageKind struct {
	Count            int64 `json:"count"`
	ActiveCount      int64 `json:"active_count"`
	Bytes            int64 `json:"bytes"`
	ReclaimableBytes int64 `json:"reclaimable_bytes"`
}

type ImageDiskUsage struct {
	TotalCount       int64 `json:"total_count"`
	ActiveCount      int64 `json:"active_count"`
	TotalBytes       int64 `json:"total_bytes"`
	ReclaimableBytes int64 `json:"reclaimable_bytes"`
}

type ImagePruneReq struct {
	OlderThanSeconds int64    `json:"older_than_seconds"`
	ProtectedDigests []string `json:"protected_digests,omitempty"`
}

type ImagePruneResult struct {
	Deleted        int   `json:"deleted"`
	ReclaimedBytes int64 `json:"reclaimed_bytes"`
	// Failed counts images Docker refused to remove, and Errors gives the
	// first few reasons, so a clean-up that removed nothing says why.
	Failed int      `json:"failed"`
	Errors []string `json:"errors,omitempty"`
}

type BuildCachePruneResult struct {
	// ReclaimedBytes is exact for Docker's own builder. For a BuildKit
	// container it is read from buildx's summary, which rounds to three
	// figures (20.9GB).
	ReclaimedBytes int64    `json:"reclaimed_bytes"`
	Errors         []string `json:"errors,omitempty"`
}

type ContainerFilter struct {
	// ComposeProject filters by the compose project label; empty = all.
	ComposeProject string `json:"compose_project,omitempty"`
}

type Container struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Image          string `json:"image"`
	State          string `json:"state"`
	Health         string `json:"health"`
	RestartCount   int    `json:"restart_count"`
	ComposeProject string `json:"compose_project,omitempty"`
	ComposeService string `json:"compose_service,omitempty"`
	// ComposeWorkingDir is the directory Compose ran in when it created the
	// container, from the com.docker.compose.project.working_dir label.
	ComposeWorkingDir string `json:"compose_working_dir,omitempty"`
	// ConfigHash is the com.docker.compose.config-hash label: the hash of
	// the service configuration Compose created the container from.
	ConfigHash string `json:"config_hash,omitempty"`
	// ImageID is the local ID of the image the container runs.
	ImageID string `json:"image_id,omitempty"`
	// Volumes names the Docker volumes the container mounts.
	Volumes []string `json:"volumes,omitempty"`
	// IPAddress is the container's address on one of its networks, chosen the
	// same way every time (default network first, then by name). It is reachable
	// from the host on standard bridge networking; used for proxy upstreams.
	IPAddress string    `json:"ip_address,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type LogOpts struct {
	Follow bool `json:"follow"`
	Tail   int  `json:"tail"` // 0 = default (e.g. 200 lines)
	// Since starts the logs after this time and returns every line from
	// then on, so Tail is ignored. A merged follow uses it to pick up where
	// the tail it already sent ended.
	Since time.Time `json:"since,omitzero"`
}

type ContainerStats struct {
	ContainerID string  `json:"container_id"`
	CPUPercent  float64 `json:"cpu_percent"`
	MemoryBytes uint64  `json:"memory_bytes"`
	MemoryLimit uint64  `json:"memory_limit"`
	NetRxBytes  uint64  `json:"net_rx_bytes"`
	NetTxBytes  uint64  `json:"net_tx_bytes"`
}

type DockerEvent struct {
	Type   string    `json:"type"`   // "container"
	Action string    `json:"action"` // "die", "health_status: unhealthy", ...
	ID     string    `json:"id"`
	Name   string    `json:"name"`
	Time   time.Time `json:"time"`
	// Project and Service are the container's Compose labels, empty for a
	// container Compose did not create.
	Project string `json:"project,omitempty"`
	Service string `json:"service,omitempty"`
	// ExitCode is set on "die" events.
	ExitCode string `json:"exit_code,omitempty"`
}

// ---------------------------------------------------------------------------
// Proxy (Caddy)

// ProxyAgent manages the reverse-proxy routes Windlass owns. It applies the
// full desired state of Windlass-managed routes (tagged with windlass_* IDs
// in Caddy) via targeted admin-API calls and never rewrites configuration it
// does not own.
type ProxyAgent interface {
	// Available reports whether the Caddy admin API is reachable.
	Available(ctx context.Context) (ProxyInfo, error)
	ApplyRoutes(ctx context.Context, routes []Route) error
	CurrentRoutes(ctx context.Context) ([]Route, error)
	// RoutesInstalled reports whether Caddy still holds the Windlass routes
	// object. A Caddy reload or restart loads its own config file and drops
	// every object added through the admin API.
	RoutesInstalled(ctx context.Context) (bool, error)
	// ResumeState reports whether a Caddy restart keeps the Windlass routes.
	ResumeState(ctx context.Context) (CaddyResume, error)
	// ApplyPanelDomain converges the separately owned panel route. An empty
	// hostname removes that route without touching application/user routes.
	ApplyPanelDomain(ctx context.Context, hostname string) error
}

// CaddyResume says what a Caddy restart does to the routes Windlass applied.
type CaddyResume string

const (
	// ResumeOn: Caddy runs with the installer's --resume drop-in and starts
	// from the config Windlass last applied.
	ResumeOn CaddyResume = "on"
	// ResumeOff: Caddy still has the installer's admin-only Caddyfile but no
	// drop-in, so a restart drops every route until Windlass restores them.
	// Rerunning the installer with --caddy-resume fixes it.
	ResumeOff CaddyResume = "off"
	// ResumeNotOurs: Caddy has a Caddyfile someone else wrote, is not a
	// systemd service, or cannot be read from here (container installs).
	// Windlass leaves its restart behaviour alone.
	ResumeNotOurs CaddyResume = "not_ours"
	// ResumeIgnoresCaddyfile: the drop-in is there but the Caddyfile is no
	// longer the admin-only one, so Caddy ignores its edits on reload and
	// restart. Removing the drop-in hands Caddy back to the Caddyfile.
	ResumeIgnoresCaddyfile CaddyResume = "ignores_caddyfile"
)

type ProxyInfo struct {
	Available bool   `json:"available"`
	Version   string `json:"version"`
}

type Route struct {
	// ID is the stable Caddy @id ("windlass_<project>_<n>").
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	// Upstream is the dial target, e.g. "crm-web-1:3000" or "127.0.0.1:3000".
	Upstream string `json:"upstream"`
	TLS      bool   `json:"tls"` // automatic HTTPS
	// NoIndex adds "X-Robots-Tag: noindex" to every response, so search
	// engines leave a staging site out.
	NoIndex bool `json:"no_index,omitempty"`
	// BasicAuth asks every visitor for this account before anything else
	// runs. Nil leaves the route open.
	BasicAuth *RouteAuth `json:"basic_auth,omitempty"`
}

// RouteAuth is one HTTP basic auth account. Hash is bcrypt, never the
// password.
type RouteAuth struct {
	User string `json:"user"`
	Hash string `json:"hash"`
}

// ---------------------------------------------------------------------------
// Filesystem (scoped to the projects root)

// FSAgent performs file operations strictly inside the projects root; paths
// are project-relative and validated against traversal.
type FSAgent interface {
	// DiscoverProjects returns valid project directory names that contain a
	// compose.yaml or compose.yml. It is the basis for rebuilding SQLite's
	// project index from the filesystem.
	DiscoverProjects(ctx context.Context) ([]string, error)
	// SkippedProjects names the directories that hold a Compose file but
	// are not discovered, so a scan can say why instead of staying silent.
	SkippedProjects(ctx context.Context) ([]SkippedProject, error)
	ReadFile(ctx context.Context, project, rel string) ([]byte, error)
	// WriteFile writes atomically (temp file + rename).
	WriteFile(ctx context.Context, project, rel string, data []byte, mode fs.FileMode) error
	List(ctx context.Context, project, rel string) ([]FileInfo, error)
	// EnsureProject creates the project directory if needed and returns its
	// absolute path on the node.
	EnsureProject(ctx context.Context, project string) (string, error)
	RemoveProject(ctx context.Context, project string) error
	// ArchiveProject writes a tar.gz of the project directory into the
	// node's backups dir and returns its absolute path and size. Files the
	// node's user cannot read, such as a database directory a container
	// owns, are copied through Docker with their owners and modes kept, and
	// named in ArchiveInfo.Owned; where Docker cannot do that they are left
	// out and named in ArchiveInfo.Skipped. The named volumes in
	// req.Volumes are copied through Docker into the archive under
	// VolumesArchiveDir, one directory per volume key. With req.Recipients
	// the tar.gz is encrypted with age as it is written, so no plaintext
	// archive reaches the disk, and the name ends .tar.gz.age.
	ArchiveProject(ctx context.Context, project string, req ArchiveReq) (ArchiveInfo, error)
	// DecryptArchive decrypts an age archive in the backups dir with
	// identity, an age secret key, into a new private file there and
	// returns its path; the caller removes it with RemoveArchive. The whole
	// file is decrypted, so every chunk's authentication is checked, before
	// it returns, and on any error nothing is left behind. ErrWrongKey and
	// ErrNotAKey say the identity was the problem. The identity is never
	// stored or put in an error.
	DecryptArchive(ctx context.Context, archivePath, identity string) (string, error)
	// SpoolFile copies r into a new private file in the backups dir and
	// returns its path and size. The caller removes it with RemoveArchive.
	SpoolFile(ctx context.Context, r io.Reader) (path string, size int64, err error)
	// RestoreProject replaces the project directory contents with the
	// archive's (which must have been produced by ArchiveProject). Paths
	// the archive copied through Docker go back with their owners; paths it
	// skipped are kept from the project as it is. An error matching
	// ErrRestoreLeftover means the restore is in place but the old files
	// could not all be removed.
	//
	// volumes are the keys of the archived volumes to put back as well;
	// none are touched unless named. Each must have been copied whole, and
	// no running container may mount it. A volume's old contents are kept
	// until the project directory is in place, so a failure leaves both as
	// they were.
	RestoreProject(ctx context.Context, project, archivePath string, volumes []string) error
	// OpenArchive opens a file inside the backups dir, an archive or a
	// spool, for reading.
	OpenArchive(ctx context.Context, archivePath string) (io.ReadCloser, error)
	// ArchiveSHA256 returns the hex SHA-256 of a file inside the backups dir.
	ArchiveSHA256(ctx context.Context, archivePath string) (string, error)
	// BackupsDir returns the node's backups directory, creating it if
	// needed. Remote-destination restores download into it.
	BackupsDir(ctx context.Context) (string, error)
	// RemoveArchive deletes an archive file inside the backups dir.
	RemoveArchive(ctx context.Context, archivePath string) error
	// CopyProject copies project from into project to, which must exist,
	// leaving out the top-level entries named in skip. Symbolic links are
	// kept only when they point inside to. Entries that cannot be read are
	// returned rather than failing the copy.
	CopyProject(ctx context.Context, from, to string, skip []string) (skipped []string, err error)
	// Usage reports the bytes a project directory holds, leaving out the
	// top-level entries named in skip.
	Usage(ctx context.Context, project string, skip []string) (int64, error)
	// FreeSpace reports the bytes free on the projects volume.
	FreeSpace(ctx context.Context) (uint64, error)
}

// BackupStagingDir is the project-relative directory a restore extracts a
// backup's database dump into. ArchiveProject never archives it.
const BackupStagingDir = ".windlass/backup"

// VolumesArchiveDir is the archive directory that holds a backup's named
// volumes, one directory per compose volume key. The project walk never
// archives a project directory of that name, and a restore never writes it
// into the project.
const VolumesArchiveDir = ".windlass/volumes"

// ErrRestoreLeftover is a restore that put the archive in place but could
// not remove every file it replaced, such as one a container owns. The
// error names the hidden directory those files were moved to.
var ErrRestoreLeftover = errors.New("restored, but the replaced files could not all be removed")

// ErrWrongKey is an age secret key that does not open the archive.
var ErrWrongKey = errors.New("this key does not open the backup")

// ErrNotAKey is text that is not an age secret key.
var ErrNotAKey = errors.New("that is not an age secret key (AGE-SECRET-KEY-1...)")

// ArchiveReq is what ArchiveProject adds to and leaves out of the project
// directory.
type ArchiveReq struct {
	// ExtraFiles are injected into the archive without modifying the live
	// project: each maps an archive path to a file SpoolFile wrote, which
	// the archive copies from disk so a large dump never sits in memory.
	ExtraFiles map[string]string
	// Skip maps project-relative slash paths to leave out to the reason,
	// such as a database's files when its dump is in the archive. Copying a
	// running database's files is not a backup of it.
	Skip map[string]string
	// Volumes are the named volumes to copy into the archive.
	Volumes []ArchiveVolume
	// Recipients are the age public keys to encrypt the archive to; any
	// one of their secret keys opens it. None leaves the archive plain.
	Recipients []string
}

// ArchiveVolume is a named volume to back up: its compose key, which names
// its directory in the archive, and its Docker name.
type ArchiveVolume struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

// VolumeResult is what a backup did with one of the project's named volumes.
type VolumeResult struct {
	Key  string `json:"key"`
	Name string `json:"name,omitempty"`
	// Status is VolumeIncluded, VolumeSkipped or VolumeFailed.
	Status string `json:"status"`
	// Reason says why a volume was skipped or failed.
	Reason string `json:"reason,omitempty"`
	// Note qualifies an included volume, such as one a container wrote to
	// while it was copied.
	Note string `json:"note,omitempty"`
	// Size is the bytes of file data copied.
	Size int64 `json:"size,omitempty"`
}

// Values of VolumeResult.Status.
const (
	VolumeIncluded = "included"
	VolumeSkipped  = "skipped"
	VolumeFailed   = "failed"
)

type ArchiveInfo struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	// SHA256 is the hex SHA-256 of the archive file as written.
	SHA256 string `json:"sha256"`
	// Owned are the project-relative paths copied through Docker because
	// the node's user could not read them.
	Owned []string `json:"owned,omitempty"`
	// Skipped are the paths left out, each with why.
	Skipped []SkippedPath `json:"skipped,omitempty"`
	// Volumes says what happened to each volume ArchiveReq named: included,
	// skipped when Docker has no such volume, or failed part way, in which
	// case the archive's copy of it is never restored.
	Volumes []VolumeResult `json:"volumes,omitempty"`
}

// SkippedPath is a project path a backup left out.
type SkippedPath struct {
	Path string `json:"path"`
	// Kind is SkipRequested for a path the caller asked to leave out, or
	// SkipUnreadable for one no one could copy.
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// Values of SkippedPath.Kind.
const (
	SkipRequested  = "requested"
	SkipUnreadable = "unreadable"
)

type FileInfo struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	IsDir   bool      `json:"is_dir"`
	ModTime time.Time `json:"mod_time"`
}

// ---------------------------------------------------------------------------
// Exec (interactive terminal)

// ExecAgent starts interactive sessions inside containers. This is the only
// bidirectional streaming surface; over a future wire transport it becomes a
// bidirectional RPC carrying opaque bytes.
type ExecAgent interface {
	Start(ctx context.Context, req ExecReq) (ExecSession, error)
}

type ExecReq struct {
	ContainerID string   `json:"container_id"`
	Cmd         []string `json:"cmd"` // e.g. ["/bin/sh"]
	TTY         bool     `json:"tty"`
	Cols        uint16   `json:"cols"`
	Rows        uint16   `json:"rows"`
	// Stdin attaches standard input without a TTY, for streaming data into
	// a command. The caller ends the input with CloseWrite.
	Stdin bool `json:"stdin,omitempty"`
}

type ExecSession interface {
	Write(p []byte) error
	Resize(cols, rows uint16) error
	// Output delivers the command's output and is closed when the command
	// ends. With a TTY it is the terminal stream; without one it is stdout
	// only.
	Output() <-chan []byte
	// Wait blocks until the session ends and returns the exit code. Without a
	// TTY, a non-zero exit also returns an error carrying the end of stderr.
	Wait() (int, error)
	// CloseWrite ends the command's input, as end of file, while its output
	// keeps flowing.
	CloseWrite() error
	Close() error
}

// ---------------------------------------------------------------------------
// Host

type HostAgent interface {
	Metrics(ctx context.Context) (HostMetrics, error)
	HTTPCheck(ctx context.Context, req HTTPCheckReq) (HTTPCheckResult, error)
	// GitSync clones or updates a repository into a project directory.
	GitSync(ctx context.Context, req GitSyncReq, out LogSink) (GitSyncResult, error)
	// GitLog lists the commits in a project's checkout that To has and From
	// does not, newest first. It reads only the local repository.
	GitLog(ctx context.Context, req GitLogReq) (GitLogResult, error)
	// GitRemoteHead reads the commit a branch points at on the remote,
	// without touching any checkout.
	GitRemoteHead(ctx context.Context, req GitRemoteHeadReq) (string, error)
	// GitTracked lists the files named name, at any depth, that Git tracks
	// in a project's checkout in src/, as paths relative to the project
	// directory. A project with no checkout tracks none.
	GitTracked(ctx context.Context, project, name string) ([]string, error)
	// ProbeDomain looks a hostname up in DNS, says which answers are this
	// server's own addresses, checks Caddy's listeners on 80 and 443, and
	// reads the certificate Caddy serves for the hostname. Every check runs
	// from this server: it proves the listener, not the firewall.
	ProbeDomain(ctx context.Context, hostname string) (DomainProbe, error)
}

// DomainProbe is what ProbeDomain found. A failed step leaves its error
// text and does not stop the others.
type DomainProbe struct {
	// Addresses are the DNS answers (A and AAAA).
	Addresses []string `json:"addresses"`
	// NotFound is true when DNS says the name has no records.
	NotFound bool   `json:"not_found,omitempty"`
	DNSError string `json:"dns_error,omitempty"`
	// Local lists the answers this server can bind, so its own addresses.
	Local []string `json:"local"`
	// Outbound is the source address this server uses to reach the
	// internet. A private one means the server sits behind NAT, and its
	// public address cannot be read from here.
	Outbound string `json:"outbound,omitempty"`
	// Listen80 and Listen443 say whether Caddy accepts connections there.
	Listen80  bool `json:"listen_80"`
	Listen443 bool `json:"listen_443"`
	// Cert is the certificate Caddy presents for the hostname; nil when
	// the TLS handshake failed, with the reason in CertError.
	Cert      *CertInfo `json:"cert,omitempty"`
	CertError string    `json:"cert_error,omitempty"`
}

// CertInfo describes a served certificate.
type CertInfo struct {
	Issuer   string    `json:"issuer"`
	NotAfter time.Time `json:"not_after"`
	// Trusted is true when the chain verifies against the system roots for
	// the hostname; VerifyError says why not.
	Trusted     bool   `json:"trusted"`
	VerifyError string `json:"verify_error,omitempty"`
}

type GitLogReq struct {
	Project string `json:"project"`
	// Subdir holding the checkout (default "src").
	Subdir string `json:"subdir,omitempty"`
	From   string `json:"from"`
	To     string `json:"to"`
	// Limit caps the commits returned; More says whether there were others.
	Limit int `json:"limit"`
}

type GitCommit struct {
	Hash    string    `json:"hash"`
	Subject string    `json:"subject"`
	Author  string    `json:"author"`
	Time    time.Time `json:"time"`
}

type GitLogResult struct {
	Commits []GitCommit `json:"commits"`
	More    bool        `json:"more"`
}

// ErrUnknownCommit is returned by GitLog when the checkout does not have
// From or To, as after a force push or when the two projects track
// unrelated histories.
var ErrUnknownCommit = errors.New("commit is not in the checkout")

type GitRemoteHeadReq struct {
	URL    string `json:"url"`
	Branch string `json:"branch"`
	// Token as in GitSyncReq; never written to disk.
	Token string `json:"token,omitempty"`
}

// ErrBranchNotFound is returned by GitRemoteHead when the remote has no
// such branch.
var ErrBranchNotFound = errors.New("branch not found at the remote")

type HTTPCheckReq struct {
	URL     string `json:"url"`
	Timeout int    `json:"timeout_seconds"`
	// Dial, an IP and port, sends the request there over plain HTTP instead,
	// with the URL's host as the Host header, the way Caddy proxies it. A
	// staging's checks use it to get past the password on its domain.
	Dial string `json:"dial,omitempty"`
}

type HTTPCheckResult struct {
	StatusCode int    `json:"status_code"`
	Body       string `json:"body"`
	// BehindPassword is set when Dial could not connect (Windlass in a
	// container cannot reach app networks), the check went through the URL
	// instead, and the staging password answered it: the route is up, but
	// the app behind it was not checked.
	BehindPassword bool `json:"behind_password,omitempty"`
}

type HostMetrics struct {
	CPUPercent    float64 `json:"cpu_percent"`
	MemoryUsed    uint64  `json:"memory_used"`
	MemoryTotal   uint64  `json:"memory_total"`
	DiskUsed      uint64  `json:"disk_used"`
	DiskTotal     uint64  `json:"disk_total"`
	Load1         float64 `json:"load1"`
	UptimeSeconds uint64  `json:"uptime_seconds"`
}

type GitSyncReq struct {
	Project string `json:"project"`
	// Subdir inside the project directory to sync into (default "src").
	Subdir string `json:"subdir,omitempty"`
	URL    string `json:"url"`
	Branch string `json:"branch"`
	// Commit pins the checkout; empty means branch head (the resolved commit
	// is returned so deployments are reproducible).
	Commit string `json:"commit,omitempty"`
	// Token is injected as HTTP basic auth for private repositories. It is
	// never written to disk.
	Token string `json:"token,omitempty"`
	// RequireOnBranch refuses Commit, before anything is checked out, unless
	// it is on Branch at the remote. A promotion uses it so live only ever
	// runs code that has been merged into the branch it deploys.
	RequireOnBranch bool `json:"require_on_branch,omitempty"`
}

// ErrNotOnBranch is returned by GitSync when RequireOnBranch refuses a commit.
var ErrNotOnBranch = errors.New("commit is not on the branch")

type GitSyncResult struct {
	Commit string `json:"commit"` // resolved HEAD after sync
}
