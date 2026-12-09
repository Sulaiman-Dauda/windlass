// Package attention lists what on the server needs a person: a project whose
// last deploy failed, a disk nearly full, a project with volumes and no
// backup schedule, a project whose containers differ from its files, a
// domain whose DNS points elsewhere, Caddy not answering, a panel update. The dashboard shows the list; alerts send
// the same conditions when they change.
//
// It only reads. One check costs a handful of SQLite queries, one container
// list, one host reading and one Caddy admin call, never a Docker or Compose
// call per project, and the result is cached so a dashboard polling it adds
// little. Drift needs two Compose commands per project, so it is swept in
// the background at most every DriftTTL and the list reads the last sweep.
package attention

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/backups"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/internal/update"
)

// Kinds of item. Alerts key their debounce on Kind and Project.
const (
	KindDeployFailed = "deploy_failed"
	KindDisk         = "disk"
	KindNoBackup     = "no_backup"
	KindBackupFailed = "backup_failed"
	// KindBackupUnverified: the latest check of a project's database dump
	// failed, or could not run.
	KindBackupUnverified = "backup_unverified"
	// KindBackupKeyChanged: a finished backup was encrypted to other keys
	// than the one before it, so whoever changed them is seen.
	KindBackupKeyChanged = "backup_key_changed"
	KindProxy            = "proxy"
	KindUpdate           = "update"
	KindCaddyResume      = "caddy_resume"
	KindBinaryOwner      = "binary_owner"
)

// Tones, most urgent first. The list is sorted by them.
const (
	ToneError = "error"
	ToneWarn  = "warn"
	ToneInfo  = "info"
)

// DiskPercentSetting is the settings key for the disk warning threshold, a
// whole percentage of the projects volume. DefaultDiskPercent applies when
// it is unset or not a number from 50 to 99.
const (
	DiskPercentSetting = "attention_disk_percent"
	DefaultDiskPercent = 85
)

// Item is one row. Title is the line a person reads first; Detail says what
// it means or what to do; Link and Action are where to go and the button's
// words.
type Item struct {
	Kind    string `json:"kind"`
	Tone    string `json:"tone"`
	Project string `json:"project,omitempty"`
	Title   string `json:"title"`
	Detail  string `json:"detail,omitempty"`
	Link    string `json:"link,omitempty"`
	Action  string `json:"action,omitempty"`
	// Command is a shell command that fixes the item, run on the server.
	Command string `json:"command,omitempty"`
	// Group holds the per-project rows a grouped item stands for, each with
	// its own project, detail and link. Only Group sets it.
	Group []Item `json:"group,omitempty"`
}

// List is the result of one check.
type List struct {
	CheckedAt time.Time `json:"checked_at"`
	Items     []Item    `json:"items"`
}

// UpdateChecker is the part of the update service the list needs.
type UpdateChecker interface {
	Check(ctx context.Context) (update.Release, error)
}

// PanelDomainer reports the panel's own hostname, "" when it has none.
type PanelDomainer interface {
	PanelDomain(ctx context.Context) (string, error)
}

// Service builds and caches the list.
type Service struct {
	q      *db.Queries
	agent  agent.Agent
	panel  PanelDomainer
	update UpdateChecker
	logger *slog.Logger

	// TTL is how long a list is served from cache. UpdateTTL is how long an
	// update check is kept, and UpdateRetry how long a failed one waits.
	TTL         time.Duration
	UpdateTTL   time.Duration
	UpdateRetry time.Duration
	// ServiceOwnsBinary reports the binary owner problem binaryOwnerItem
	// shows; tests replace it.
	ServiceOwnsBinary func() bool

	mu     sync.Mutex
	cached List
	expiry time.Time

	upMu      sync.Mutex
	release   update.Release
	upExpiry  time.Time
	upRunning bool

	driftMu      sync.Mutex
	drift        DriftChecker
	driftRows    []Item
	driftExpiry  time.Time
	driftRunning bool

	dnsMu      sync.Mutex
	dnsRows    []Item
	dnsExpiry  time.Time
	dnsRunning bool
}

// New returns a Service. update may be nil, which leaves the update row out.
func New(q *db.Queries, a agent.Agent, panel PanelDomainer, up UpdateChecker, logger *slog.Logger) *Service {
	return &Service{q: q, agent: a, panel: panel, update: up, logger: logger,
		TTL: 30 * time.Second, UpdateTTL: 6 * time.Hour, UpdateRetry: time.Hour,
		ServiceOwnsBinary: update.ServiceOwnsBinary}
}

// buildTimeout bounds one check of every source.
const buildTimeout = 20 * time.Second

// List returns the current list, from cache when it is fresh.
func (s *Service) List(ctx context.Context) (List, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.expiry) {
		return s.cached, nil
	}
	// The list is cached for every user, so one closed tab must not cancel
	// the check and leave a false "Caddy is not answering" for the TTL.
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), buildTimeout)
	defer cancel()
	list, err := s.build(bctx)
	if err != nil {
		return List{}, err
	}
	s.cached, s.expiry = list, time.Now().Add(s.TTL)
	return list, nil
}

// Invalidate drops the cached list, so the next List checks again.
func (s *Service) Invalidate() {
	s.mu.Lock()
	s.expiry = time.Time{}
	s.mu.Unlock()
}

func (s *Service) build(ctx context.Context) (List, error) {
	list := List{CheckedAt: time.Now().UTC(), Items: []Item{}}

	// SQLite is the panel's own state: if it fails there is no list to give.
	failed, err := s.q.ListLatestFailedDeployments(ctx)
	if err != nil {
		return List{}, fmt.Errorf("list failed deployments: %w", err)
	}
	for _, f := range failed {
		list.Items = append(list.Items, deployItem(f))
	}
	backupProblems, err := s.q.ListLatestBackupProblems(ctx)
	if err != nil {
		return List{}, fmt.Errorf("list failed backups: %w", err)
	}
	for _, b := range backupProblems {
		list.Items = append(list.Items, backupFailedItem(b))
	}
	verifyProblems, err := s.q.ListLatestVerifyProblems(ctx)
	if err != nil {
		return List{}, fmt.Errorf("list unverified backups: %w", err)
	}
	for _, b := range verifyProblems {
		list.Items = append(list.Items, backupUnverifiedItem(b))
	}
	// One unreadable record must not take the whole list, and every alert
	// with it.
	if it, ok, err := BackupKeyChanged(ctx, s.q, list.CheckedAt); err != nil {
		s.logger.Warn("attention: read the backup keys used", "error", err)
	} else if ok {
		list.Items = append(list.Items, it)
	}
	projects, err := s.q.ListProjects(ctx)
	if err != nil {
		return List{}, fmt.Errorf("list projects: %w", err)
	}
	schedules, err := s.q.ListDueSchedules(ctx)
	if err != nil {
		return List{}, fmt.Errorf("list backup schedules: %w", err)
	}
	domains, err := s.q.ListAllDomains(ctx)
	if err != nil {
		return List{}, fmt.Errorf("list domains: %w", err)
	}

	// Each outside source degrades on its own: Docker being down must not
	// hide a full disk.
	if m, err := s.agent.Host().Metrics(ctx); err == nil {
		if item, ok := diskItem(m, s.diskPercent(ctx)); ok {
			list.Items = append(list.Items, item)
		}
	} else {
		s.logger.Debug("attention: host metrics", "error", err)
	}
	if containers, err := s.agent.Docker().ListContainers(ctx, agent.ContainerFilter{}); err == nil {
		list.Items = append(list.Items, backupItems(projects, schedules, containers)...)
		list.Items = append(list.Items, s.driftItems(containers)...)
	} else {
		s.logger.Debug("attention: list containers", "error", err)
	}
	list.Items = append(list.Items, s.dnsItems(domains)...)
	haveDomains := s.haveDomains(ctx, len(domains) > 0)
	if item, ok := s.proxyItem(ctx, haveDomains); ok {
		list.Items = append(list.Items, item)
	} else if item, ok := s.resumeItem(ctx, haveDomains); ok {
		list.Items = append(list.Items, item)
	}
	if item, ok := s.updateItem(); ok {
		list.Items = append(list.Items, item)
	}
	if item, ok := s.binaryOwnerItem(); ok {
		list.Items = append(list.Items, item)
	}

	rank := map[string]int{ToneError: 0, ToneWarn: 1, ToneInfo: 2}
	sort.SliceStable(list.Items, func(i, j int) bool {
		return rank[list.Items[i].Tone] < rank[list.Items[j].Tone]
	})
	return list, nil
}

// groupedKinds are the per-project info rows Group folds together, with
// the title for n of them.
var groupedKinds = map[string]func(n int) string{
	KindNoBackup: func(n int) string { return fmt.Sprintf("%d projects have volumes and no backup schedule", n) },
	KindDrift:    func(n int) string { return fmt.Sprintf("%d projects differ from their files", n) },
}

// groupedDetail is the detail of a grouped row, the part of each member's
// detail that is the same for every project.
var groupedDetail = map[string]string{
	KindNoBackup: "A scheduled backup keeps the project files and a dump of each database it finds.",
	KindDrift:    "A deploy brings each project's containers in line with its files.",
}

// Group folds two or more no backup rows into one, and the same for drift,
// in the place of the first, so a server with many projects gets a short
// list. The rows it replaces are kept in the new row's Group. It does not
// change the list it is given. Alerts read the list before grouping, since
// they track each project on its own.
func Group(items []Item) []Item {
	count := map[string]int{}
	for _, it := range items {
		if groupedKinds[it.Kind] != nil {
			count[it.Kind]++
		}
	}
	out := make([]Item, 0, len(items))
	at := map[string]int{}
	for _, it := range items {
		if count[it.Kind] < 2 {
			out = append(out, it)
			continue
		}
		i, ok := at[it.Kind]
		if !ok {
			at[it.Kind] = len(out)
			out = append(out, Item{Kind: it.Kind, Tone: it.Tone, Title: groupedKinds[it.Kind](count[it.Kind]),
				Detail: groupedDetail[it.Kind]})
			i = len(out) - 1
		}
		out[i].Group = append(out[i].Group, it)
	}
	return out
}

// stepWords turns a deploy step into the words after "failed".
var stepWords = map[string]string{
	"preparing": "while preparing",
	"syncing":   "while syncing Git",
	"pulling":   "while pulling images",
	"building":  "while building",
	"applying":  "while starting services",
	"verifying": "health checks",
}

// failedVolumes returns the volumes a backup's volumes column records as
// failed.
func failedVolumes(raw string) []agent.VolumeResult {
	var vols []agent.VolumeResult
	if raw == "" || json.Unmarshal([]byte(raw), &vols) != nil {
		return nil
	}
	return slices.DeleteFunc(vols, func(v agent.VolumeResult) bool { return v.Status != agent.VolumeFailed })
}

// backupFailedItem says a project's latest backup failed, or finished
// without the database dump or a volume it should hold. The others matter
// as much: the row says "done" while the data somebody would restore is
// missing.
func backupFailedItem(b db.ListLatestBackupProblemsRow) Item {
	what := "manual"
	if b.Kind == "scheduled" {
		what = "scheduled"
	}
	title := fmt.Sprintf("%s: the latest %s backup failed", b.ProjectName, what)
	reason := firstLine(b.Error.String)
	switch failed := failedVolumes(b.Volumes); {
	case b.Status != "done":
	case b.DbDump.String == "failed":
		title = fmt.Sprintf("%s: the latest %s backup has no database dump", b.ProjectName, what)
		reason = firstLine(b.DbDumpError.String)
	case len(failed) == 1 && failed[0].Key != "":
		title = fmt.Sprintf("%s: the latest %s backup could not copy volume %s", b.ProjectName, what, failed[0].Key)
		reason = firstLine(failed[0].Reason)
	case len(failed) > 0:
		title = fmt.Sprintf("%s: the latest %s backup could not copy every volume", b.ProjectName, what)
		reason = firstLine(failed[0].Reason)
	}
	detail := "The backups tab has the details."
	if reason != "" {
		detail = strings.TrimRight(reason, ".") + "."
	}
	return Item{Kind: KindBackupFailed, Tone: ToneError, Project: b.ProjectName, Title: title,
		Detail: detail, Link: "/projects/" + b.ProjectName + "/backups", Action: "View backups"}
}

// backupUnverifiedItem says the latest check of a project's database dump
// found it would not restore, or could not run. The backup itself is kept.
func backupUnverifiedItem(b db.ListLatestVerifyProblemsRow) Item {
	title := fmt.Sprintf("%s: the latest database dump did not pass its restore check", b.ProjectName)
	tone := ToneError
	if b.VerifyStatus == "not_run" {
		title = fmt.Sprintf("%s: the database dump's restore check could not run", b.ProjectName)
		tone = ToneWarn
	}
	detail := "The backups tab has the details."
	if reason := firstLine(b.VerifyDetail); reason != "" {
		detail = strings.TrimRight(reason, ".") + "."
	}
	return Item{Kind: KindBackupUnverified, Tone: tone, Project: b.ProjectName, Title: title,
		Detail: detail, Link: "/projects/" + b.ProjectName + "/backups", Action: "View backups"}
}

// BackupKeyChanged is the backup key change row, when there is one. Alerts
// reads it alone when the change happens, rather than the whole list.
func BackupKeyChanged(ctx context.Context, q *db.Queries, now time.Time) (Item, bool, error) {
	used, _, err := backups.LoadKeysUsed(ctx, q)
	if err != nil {
		return Item{}, false, err
	}
	it, ok := backupKeyChangedItem(used, now)
	return it, ok, nil
}

// keyChangeShown is how long a key change stays in Needs you.
const keyChangeShown = 7 * 24 * time.Hour

// backupKeyChangedItem says backups are encrypted to other keys than
// before, for keyChangeShown after the first backup that used them.
// Encryption is one setting for every project, so the row is not one
// project's.
func backupKeyChangedItem(u backups.KeysUsed, now time.Time) (Item, bool) {
	at, err := time.Parse(time.RFC3339, u.Changed)
	if err != nil || now.Sub(at) >= keyChangeShown {
		return Item{}, false
	}
	first := fmt.Sprintf("First seen on %s's backup of %s UTC", u.Project, at.UTC().Format("02/01/2006 at 15:04"))
	var title, detail string
	switch {
	case u.Previous == "":
		title = "Backups are now encrypted"
		detail = "Backups are encrypted to " + keyList(u.Keys) + ". " + first + ". Check these are your keys."
	case u.Keys == "":
		title = "Backups are no longer encrypted"
		detail = "Backups are plain. Before, they were encrypted to " + keyList(u.Previous) + ". " + first + "."
	default:
		title = "Backups are encrypted to a new key"
		detail = "Backups are encrypted to " + keyList(u.Keys) + ", before to " + keyList(u.Previous) + ". " +
			first + ". Check these are your keys."
	}
	return Item{Kind: KindBackupKeyChanged, Tone: ToneWarn, Title: title, Detail: detail,
		Link: "/settings/backups", Action: "View encryption"}, true
}

// keyList names stored age keys by their start and end.
func keyList(raw string) string {
	var short []string
	for line := range strings.Lines(raw) {
		k := strings.TrimSpace(line)
		if len(k) > 20 {
			k = k[:10] + "…" + k[len(k)-6:]
		}
		if k != "" {
			short = append(short, k)
		}
	}
	return strings.Join(short, " and ")
}

func deployItem(f db.ListLatestFailedDeploymentsRow) Item {
	title := fmt.Sprintf("%s: deploy #%d failed", f.ProjectName, f.Number)
	if words, ok := stepWords[f.FailedStep.String]; ok {
		title += " " + words
		if f.FailedStep.String == "verifying" {
			title = fmt.Sprintf("%s: deploy #%d failed its health checks", f.ProjectName, f.Number)
		}
	}
	reason := f.ErrorLine.String
	if reason == "" {
		reason = f.Error.String
	}
	reason = firstLine(reason)
	var detail string
	switch {
	case f.LiveNumber > 0:
		detail = fmt.Sprintf("The last successful deploy is #%d.", f.LiveNumber)
	default:
		detail = "No deploy of this project has succeeded yet."
	}
	if reason != "" {
		detail = strings.TrimRight(reason, ".") + ". " + detail
	}
	return Item{Kind: KindDeployFailed, Tone: ToneError, Project: f.ProjectName, Title: title,
		Detail: detail, Link: "/projects/" + f.ProjectName + "/deployments", Action: "View deploy"}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	const max = 240
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}

// MinDiskPercent and MaxDiskPercent bound the disk warning threshold.
const (
	MinDiskPercent = 50
	MaxDiskPercent = 99
)

// ErrDiskPercentRange is returned by SetDiskPercent for a value outside
// MinDiskPercent to MaxDiskPercent.
var ErrDiskPercentRange = fmt.Errorf("disk_percent must be a whole number from %d to %d", MinDiskPercent, MaxDiskPercent)

// DiskPercent returns the disk warning threshold in use.
func (s *Service) DiskPercent(ctx context.Context) int { return s.diskPercent(ctx) }

// SetDiskPercent stores the disk warning threshold and drops the cached
// list, so the next check uses it.
func (s *Service) SetDiskPercent(ctx context.Context, n int) error {
	if n < MinDiskPercent || n > MaxDiskPercent {
		return ErrDiskPercentRange
	}
	if err := s.q.SetSetting(ctx, db.SetSettingParams{Key: DiskPercentSetting, Value: strconv.Itoa(n)}); err != nil {
		return err
	}
	s.Invalidate()
	return nil
}

func (s *Service) diskPercent(ctx context.Context) int {
	raw, err := s.q.GetSetting(ctx, DiskPercentSetting)
	if err != nil {
		return DefaultDiskPercent
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < MinDiskPercent || n > MaxDiskPercent {
		return DefaultDiskPercent
	}
	return n
}

func diskItem(m agent.HostMetrics, percent int) (Item, bool) {
	if m.DiskTotal == 0 {
		return Item{}, false
	}
	used := m.DiskUsed * 100 / m.DiskTotal
	if used < uint64(percent) { //nolint:gosec // G115: percent is 50 to 99, checked when read
		return Item{}, false
	}
	return Item{Kind: KindDisk, Tone: ToneWarn,
		Title:  fmt.Sprintf("Disk is %d%% full", used),
		Detail: fmt.Sprintf("%s free of %s on the projects volume.", FormatBytes(m.DiskTotal-min(m.DiskUsed, m.DiskTotal)), FormatBytes(m.DiskTotal)),
		Link:   "/settings/system", Action: "Disk use"}, true
}

// FormatBytes prints a size in binary units the way the web UI's formatBytes
// does (web/src/ui/format.ts), so the same free space reads the same in Needs
// you, the install checks and the dashboard's disk tile: whole bytes, then one
// decimal, and no decimal from 100 up.
func FormatBytes(b uint64) string {
	units := [...]string{"B", "KiB", "MiB", "GiB", "TiB"}
	v, i := float64(b), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	switch {
	case i == 0:
		return fmt.Sprintf("%d B", b)
	case v >= 100:
		// toFixed rounds a half up and %f to even, so round first.
		return fmt.Sprintf("%.0f %s", math.Round(v), units[i])
	default:
		return fmt.Sprintf("%.1f %s", math.Round(v*10)/10, units[i])
	}
}

// backupItems names each project, staging copies aside, that has containers
// mounting volumes and no enabled backup schedule.
func backupItems(projects []db.Project, schedules []db.ListDueSchedulesRow, containers []agent.Container) []Item {
	scheduled := map[string]bool{}
	for _, s := range schedules {
		scheduled[s.ProjectName] = true
	}
	volumes := map[string]map[string]bool{}
	for _, c := range containers {
		for _, v := range c.Volumes {
			if volumes[c.ComposeProject] == nil {
				volumes[c.ComposeProject] = map[string]bool{}
			}
			volumes[c.ComposeProject][v] = true
		}
	}
	var items []Item
	for _, p := range projects {
		if p.StagingOf.Valid || scheduled[p.Name] || len(volumes[p.Name]) == 0 {
			continue
		}
		names := make([]string, 0, len(volumes[p.Name]))
		for v := range volumes[p.Name] {
			names = append(names, strings.TrimPrefix(v, p.Name+"_"))
		}
		sort.Strings(names)
		title, noun := p.Name+" has a volume and no backup schedule", "Volume"
		if len(names) > 1 {
			title, noun = p.Name+" has volumes and no backup schedule", "Volumes"
		}
		items = append(items, Item{Kind: KindNoBackup, Tone: ToneInfo, Project: p.Name, Title: title,
			Detail: noun + " " + strings.Join(names, ", ") +
				". A scheduled backup keeps the project files and a dump of each database it finds.",
			Link: "/projects/" + p.Name + "/backups", Action: "Set up backups"})
	}
	return items
}

// haveDomains reports whether anything depends on Caddy: a project domain
// or the panel's own.
func (s *Service) haveDomains(ctx context.Context, projectDomains bool) bool {
	if projectDomains || s.panel == nil {
		return projectDomains
	}
	host, err := s.panel.PanelDomain(ctx)
	return err == nil && host != ""
}

// proxyItem reports Caddy not answering when something depends on it.
func (s *Service) proxyItem(ctx context.Context, haveDomains bool) (Item, bool) {
	if !haveDomains {
		return Item{}, false
	}
	info, err := s.agent.Proxy().Available(ctx)
	if err == nil && info.Available {
		return Item{}, false
	}
	return Item{Kind: KindProxy, Tone: ToneError, Title: "Caddy is not answering",
		Detail: "Windlass cannot reach the Caddy admin API, so domain and HTTPS changes are not applied. " +
			"Check that the caddy service is running.",
		Link: "/settings/general", Action: "Panel settings"}, true
}

// ResumeCommand reruns the installer for its Caddy step only.
const ResumeCommand = "curl -fsSL https://get.windlass.run | sudo sh -s -- --caddy-resume"

// UndoResumeCommand removes the installer's drop-in.
const UndoResumeCommand = "sudo rm /etc/systemd/system/caddy.service.d/windlass-resume.conf && " +
	"sudo systemctl daemon-reload && sudo systemctl restart caddy"

// resumeItem reports a Caddy the installer set up that still starts from
// its admin-only Caddyfile, so every domain goes offline on a Caddy restart
// until Windlass puts the routes back. Servers that update themselves never
// rerun the installer, so they need the command once.
func (s *Service) resumeItem(ctx context.Context, haveDomains bool) (Item, bool) {
	if !haveDomains {
		return Item{}, false
	}
	state, err := s.agent.Proxy().ResumeState(ctx)
	if err != nil {
		return Item{}, false
	}
	if state == agent.ResumeIgnoresCaddyfile {
		return Item{Kind: KindCaddyResume, Tone: ToneWarn,
			Title: "Caddy ignores edits to its Caddyfile",
			Detail: "The Windlass resume drop-in makes Caddy start from the routes it last had, and this server's " +
				"Caddyfile has changed since it was added. Run this on the server to hand Caddy back to the Caddyfile.",
			Command: UndoResumeCommand}, true
	}
	if state != agent.ResumeOff {
		return Item{}, false
	}
	return Item{Kind: KindCaddyResume, Tone: ToneWarn,
		Title: "A Caddy restart takes your domains offline",
		Detail: "Caddy starts from its own config file, so after a restart every domain stops answering " +
			"until Windlass puts the routes back. Run this on the server once and Caddy keeps them.",
		Command: ResumeCommand}, true
}

// BinaryOwnerCommand reruns the installer, which installs a root-owned
// binary and the start hook that keeps it root-owned.
const BinaryOwnerCommand = "curl -fsSL https://get.windlass.run | sudo sh"

// binaryOwnerItem reports a panel binary the service user owns. The unit's
// sandbox keeps /usr/local/bin read-only for the panel itself, but anything
// else running as that user could replace the file, and the change would
// last through restarts. The installer's swap hook before v0.63 left
// updated binaries this way.
func (s *Service) binaryOwnerItem() (Item, bool) {
	if s.ServiceOwnsBinary == nil || !s.ServiceOwnsBinary() {
		return Item{}, false
	}
	return Item{Kind: KindBinaryOwner, Tone: ToneWarn,
		Title: "The Windlass binary is not owned by root",
		Detail: "The Windlass binary belongs to the windlass user, so a process running as that user could " +
			"replace it. Run this on the server once: it reinstalls the latest release owned by root and keeps " +
			"later updates that way. Deployed apps keep running.",
		Command: BinaryOwnerCommand}, true
}

// updateItem reads the cached update check and starts a new one in the
// background when it is stale, so a slow GitHub never holds up the list.
func (s *Service) updateItem() (Item, bool) {
	if s.update == nil {
		return Item{}, false
	}
	s.upMu.Lock()
	rel, stale := s.release, time.Now().After(s.upExpiry)
	if stale && !s.upRunning {
		s.upRunning = true
		go s.checkUpdate()
	}
	s.upMu.Unlock()
	if !rel.UpdateReady {
		return Item{}, false
	}
	detail := "This server runs " + rel.CurrentVer + ". Deployed apps keep running while the panel restarts."
	if !rel.ApplySupported {
		detail = "This server runs " + rel.CurrentVer + ". This install updates outside the panel."
	}
	return Item{Kind: KindUpdate, Tone: ToneInfo, Title: "Windlass " + rel.Version + " is available",
		Detail: detail, Link: "/settings/system", Action: "Update"}, true
}

func (s *Service) checkUpdate() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rel, err := s.update.Check(ctx)
	s.upMu.Lock()
	defer s.upMu.Unlock()
	s.upRunning = false
	if err != nil {
		s.logger.Debug("attention: update check", "error", err)
		s.upExpiry = time.Now().Add(s.UpdateRetry)
		return
	}
	s.release, s.upExpiry = rel, time.Now().Add(s.UpdateTTL)
}
