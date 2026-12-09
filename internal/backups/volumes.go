package backups

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/dbdetect"
	"github.com/windlass-dev/windlass/internal/store/db"
)

// volumeKeyPattern is a compose volume key Windlass can back up. Compose
// allows no slash in one, and the archive keeps each under its key.
var volumeKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// chooseVolumes decides which of the project's named volumes the backup
// copies. It returns those to archive and a result for every volume, with
// the ones to archive not yet given a status.
//
// A volume declared external belongs to something outside the project and
// is left out, as is one the project's schedule opts out of. The dumped
// database's volumes are left out only when the dump is in the backup;
// without it their files are the only copy of the data, so they go in, as
// do the volumes of any other database, with a note that a copy of a
// running database's files may not open cleanly.
func (s *Service) chooseVolumes(ctx context.Context, p db.Project, dump dumpResult) ([]agent.ArchiveVolume, []agent.VolumeResult) {
	cfg, err := s.agent.Compose().Config(ctx, p.Name)
	if err != nil {
		s.logger.Warn("backup could not read compose config for volumes", "project", p.Name, "error", err)
		return nil, []agent.VolumeResult{{
			Status: agent.VolumeFailed,
			Reason: clip("could not read the compose file to find the project's volumes: "+err.Error(), maxDumpReason),
		}}
	}
	if len(cfg.Volumes) == 0 {
		return nil, nil
	}
	optOut := s.skipVolumes(ctx, p.ID)
	dumped := map[string]bool{}
	if dump.status == dumpIncluded && dump.service != "" {
		svc := cfg.Services[dump.service]
		for _, m := range svc.Mounts {
			// Only the volume the database keeps its data in: one holding
			// WAL archives, init scripts or config is not in the dump.
			if m.Type == "volume" && holdsDatabaseData(m.Target, svc.Environment) {
				dumped[m.Source] = true
			}
		}
	}
	// The database the dump would have come from, when it did not.
	undumped := ""
	if dump.status != dumpIncluded {
		undumped = s.databaseService(ctx, p.Name)
	}
	chosen := undumped
	if dump.status == dumpIncluded {
		chosen = dump.service
	}
	otherDB := dbdetect.OtherVolumes(cfg, chosen)
	if undumped != "" {
		for _, m := range cfg.Services[undumped].Mounts {
			if m.Type == "volume" {
				otherDB[m.Source] = undumped
			}
		}
	}
	running, runErr := s.runningUsers(ctx, p.Name)

	var archive []agent.ArchiveVolume
	var results []agent.VolumeResult
	for _, key := range slices.Sorted(maps.Keys(cfg.Volumes)) {
		v := cfg.Volumes[key]
		res := agent.VolumeResult{Key: key, Name: v.Name}
		switch {
		case v.External:
			res.Status, res.Reason = agent.VolumeSkipped, "declared external, so it belongs outside this project"
		case optOut[key]:
			res.Status, res.Reason = agent.VolumeSkipped, "left out in this project's backup settings"
		case dumped[key]:
			res.Status, res.Reason = agent.VolumeSkipped, fmt.Sprintf("data of database service %s; the dump in this backup covers it", dump.service)
		case !volumeKeyPattern.MatchString(key) || v.Name == "":
			res.Status, res.Reason = agent.VolumeFailed, "Windlass cannot back up a volume with this name"
		default:
			var notes []string
			if svc := otherDB[key]; svc != "" {
				if svc == undumped {
					notes = append(notes, fmt.Sprintf("database service %s had no dump, so its files were copied instead", svc))
				} else {
					notes = append(notes, fmt.Sprintf("files of database service %s; only one database is dumped", svc))
				}
			}
			switch {
			case runErr != nil:
				notes = append(notes, "Windlass could not tell whether a service was using it")
			case len(running[v.Name]) > 0:
				notes = append(notes, "copied while "+strings.Join(running[v.Name], ", ")+" ran, so files being written may not match")
			}
			res.Note = strings.Join(notes, "; ")
			archive = append(archive, agent.ArchiveVolume{Key: key, Name: v.Name})
		}
		results = append(results, res)
	}
	return archive, results
}

// runningUsers maps each Docker volume the project's running containers
// mount to their services.
func (s *Service) runningUsers(ctx context.Context, project string) (map[string][]string, error) {
	containers, err := s.agent.Docker().ListContainers(ctx, agent.ContainerFilter{ComposeProject: project})
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, c := range containers {
		if c.State != "running" {
			continue
		}
		name := c.ComposeService
		if name == "" {
			name = c.Name
		}
		for _, v := range c.Volumes {
			if !slices.Contains(out[v], name) {
				out[v] = append(out[v], name)
			}
		}
	}
	for _, names := range out {
		slices.Sort(names)
	}
	return out, nil
}

// mergeVolumes gives each volume chooseVolumes sent to the archive what the
// archive did with it. One the archive does not report failed.
func mergeVolumes(archived, planned []agent.VolumeResult) []agent.VolumeResult {
	out := make([]agent.VolumeResult, 0, len(planned))
	for _, p := range planned {
		if p.Status != "" {
			out = append(out, p)
			continue
		}
		i := slices.IndexFunc(archived, func(a agent.VolumeResult) bool { return a.Key == p.Key })
		if i < 0 {
			p.Status, p.Reason = agent.VolumeFailed, "the archive did not report it"
			out = append(out, p)
			continue
		}
		a := archived[i]
		p.Status, p.Reason, p.Size = a.Status, a.Reason, a.Size
		out = append(out, p)
	}
	return out
}

// settled drops the volumes a failed run never got to.
func settled(results []agent.VolumeResult) []agent.VolumeResult {
	return slices.DeleteFunc(slices.Clone(results), func(v agent.VolumeResult) bool { return v.Status == "" })
}

// checkRoom refuses a backup with volumes when the disk the archive goes to
// cannot hold the project and its volumes. The sizes are before gzip, so
// the check is on the safe side; a backup without volumes is not checked,
// as before.
func (s *Service) checkRoom(ctx context.Context, project string, req agent.ArchiveReq) error {
	if len(req.Volumes) == 0 {
		return nil
	}
	sizes, err := s.agent.Docker().VolumeSizes(ctx)
	if err != nil {
		s.logger.Warn("backup could not read volume sizes", "project", project, "error", err)
		return nil
	}
	usage, err := s.agent.FS().Usage(ctx, project, nil)
	if err != nil {
		s.logger.Warn("backup could not read project size", "project", project, "error", err)
		return nil
	}
	free, err := s.agent.FS().FreeSpace(ctx)
	if err != nil {
		s.logger.Warn("backup could not read free space", "project", project, "error", err)
		return nil
	}
	need := usage
	for _, v := range req.Volumes {
		need += sizes[v.Name]
	}
	if need > 0 && uint64(need) > free { // #nosec G115 -- need is a sum of non-negative sizes
		return fmt.Errorf("not enough disk space: this backup needs up to %s before compression and the backups disk has %s free",
			formatBytes(uint64(need)), formatBytes(free)) // #nosec G115 -- need is a sum of non-negative sizes
	}
	return nil
}

// formatBytes formats n bytes for a message.
func formatBytes(n uint64) string {
	units := [...]string{"B", "KiB", "MiB", "GiB", "TiB"}
	v, i := float64(n), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	switch {
	case i == 0:
		return fmt.Sprintf("%d B", n)
	case v >= 100:
		// toFixed rounds a half up and %f to even, so round first.
		return fmt.Sprintf("%.0f %s", math.Round(v), units[i])
	default:
		return fmt.Sprintf("%.1f %s", math.Round(v*10)/10, units[i])
	}
}

// encodeVolumes is the volumes column value: a JSON array, or empty.
func encodeVolumes(vols []agent.VolumeResult) string {
	vols = settled(vols)
	if len(vols) == 0 {
		return ""
	}
	data, err := json.Marshal(vols)
	if err != nil {
		return ""
	}
	return string(data)
}

// DecodeVolumes reads the volumes column; anything unreadable is treated as
// no volumes.
func DecodeVolumes(raw string) []agent.VolumeResult {
	if raw == "" {
		return nil
	}
	var out []agent.VolumeResult
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

// skipVolumes is the set of volume keys the project's backups leave out.
func (s *Service) skipVolumes(ctx context.Context, projectID int64) map[string]bool {
	sched, err := s.q.GetBackupSchedule(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		s.logger.Warn("backup could not read volume settings", "project_id", projectID, "error", err)
		return nil
	}
	out := map[string]bool{}
	for _, key := range DecodeSkipVolumes(sched.SkipVolumes) {
		out[key] = true
	}
	return out
}

// DecodeSkipVolumes reads the skip_volumes column.
func DecodeSkipVolumes(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

// CheckSkipVolumes validates volume keys to leave out of backups.
func CheckSkipVolumes(keys []string) error {
	for _, key := range keys {
		if !volumeKeyPattern.MatchString(key) {
			return fmt.Errorf("invalid volume name %q", key)
		}
	}
	return nil
}

// SetSkipVolumes sets the volume keys the project's backups leave out,
// manual backups included.
func (s *Service) SetSkipVolumes(ctx context.Context, projectName string, keys []string) error {
	p, err := s.projects.Get(ctx, projectName)
	if err != nil {
		return err
	}
	raw, err := encodeSkipVolumes(keys)
	if err != nil {
		return err
	}
	return s.q.SetBackupScheduleSkipVolumes(ctx, db.SetBackupScheduleSkipVolumesParams{ProjectID: p.ID, SkipVolumes: raw})
}

// encodeSkipVolumes checks volume keys and gives the skip_volumes column
// value: a sorted JSON array without repeats, or empty.
func encodeSkipVolumes(keys []string) (string, error) {
	if err := CheckSkipVolumes(keys); err != nil {
		return "", err
	}
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	if len(keys) == 0 {
		return "", nil
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
