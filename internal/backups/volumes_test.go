package backups

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/agent/fake"
	"github.com/windlass-dev/windlass/internal/store/db"
)

// volumeProject gives shop a web service with an uploads volume, a cache
// volume, a postgres service with its data volume, and an external volume.
func volumeProject(ag *fake.Fake) {
	ag.Resolved["shop"] = agent.ResolvedConfig{
		Services: map[string]agent.ResolvedService{
			"web": {Image: "nginx", Mounts: []agent.Mount{
				{Type: "volume", Source: "uploads", Target: "/srv/uploads"},
				{Type: "volume", Source: "cache", Target: "/cache"},
				{Type: "volume", Source: "shared", Target: "/shared"},
			}},
			"db": {Image: "postgres:17", Mounts: []agent.Mount{{Type: "volume", Source: "pgdata", Target: "/var/lib/postgresql/data"}}},
		},
		Volumes: map[string]agent.ResolvedVolume{
			"uploads": {Name: "shop_uploads"},
			"cache":   {Name: "shop_cache"},
			"pgdata":  {Name: "shop_pgdata"},
			"shared":  {Name: "shared", External: true},
		},
	}
	ag.VolumeFiles["shop_uploads"] = map[string][]byte{"a.jpg": []byte("image")}
	ag.VolumeFiles["shop_cache"] = map[string][]byte{"c": []byte("cached")}
	ag.VolumeFiles["shop_pgdata"] = map[string][]byte{"PG_VERSION": []byte("17\n")}
	ag.Volumes["shop_uploads"], ag.Volumes["shop_cache"], ag.Volumes["shop_pgdata"] = 5, 6, 3
}

func volumeByKey(t *testing.T, vols []agent.VolumeResult, key string) agent.VolumeResult {
	t.Helper()
	for _, v := range vols {
		if v.Key == key {
			return v
		}
	}
	t.Fatalf("no result for volume %s in %+v", key, vols)
	return agent.VolumeResult{}
}

func TestBackupChoosesVolumes(t *testing.T) {
	web := agent.Container{ID: "web", Name: "shop-web-1", ComposeProject: "shop", ComposeService: "web", Image: "nginx",
		State: "running", Volumes: []string{"shop_uploads", "shop_cache"}}
	pg := agent.Container{ID: "pg", Name: "shop-db-1", ComposeProject: "shop", ComposeService: "db", Image: "postgres:17", State: "running"}

	t.Run("dump taken", func(t *testing.T) {
		ctx := context.Background()
		s, ag, q := newRunEnv(t)
		volumeProject(ag)
		ag.Containers = []agent.Container{web, pg}
		ag.ExecScripts["pg"] = fake.ExecScript{Output: "CREATE TABLE marker;"}
		if err := s.SetSkipVolumes(ctx, "shop", []string{"cache"}); err != nil {
			t.Fatal(err)
		}
		rec, err := s.Run(ctx, "shop", "manual", "local", false)
		if err != nil {
			t.Fatal(err)
		}
		vols := DecodeVolumes(rec.Volumes)
		if len(vols) != 4 {
			t.Fatalf("volumes = %+v, want 4", vols)
		}
		up := volumeByKey(t, vols, "uploads")
		if up.Status != agent.VolumeIncluded || up.Size != 5 || up.Name != "shop_uploads" || !strings.Contains(up.Note, "copied while web ran") {
			t.Fatalf("uploads = %+v", up)
		}
		for key, reason := range map[string]string{"cache": "backup settings", "pgdata": "dump in this backup covers it", "shared": "external"} {
			if v := volumeByKey(t, vols, key); v.Status != agent.VolumeSkipped || !strings.Contains(v.Reason, reason) {
				t.Errorf("%s = %+v, want skipped for %q", key, v, reason)
			}
		}
		snap := ag.Archives[rec.Path]
		if string(snap[".windlass/volumes/uploads/a.jpg"]) != "image" {
			t.Fatal("uploads is not in the archive")
		}
		for name := range snap {
			if strings.HasPrefix(name, ".windlass/volumes/cache") || strings.HasPrefix(name, ".windlass/volumes/pgdata") {
				t.Fatalf("archive holds %s", name)
			}
		}
		rows, err := q.ListProjectBackups(ctx, "shop")
		if err != nil || len(rows) != 1 || rows[0].Volumes != rec.Volumes {
			t.Fatalf("stored volumes = %v, %v", rows, err)
		}
	})

	t.Run("dump taken keeps the database's other volumes", func(t *testing.T) {
		s, ag, _ := newRunEnv(t)
		volumeProject(ag)
		cfg := ag.Resolved["shop"]
		db := cfg.Services["db"]
		db.Mounts = append(slices.Clone(db.Mounts), agent.Mount{Type: "volume", Source: "pgwal", Target: "/wal-archive"})
		cfg.Services["db"] = db
		cfg.Volumes["pgwal"] = agent.ResolvedVolume{Name: "shop_pgwal"}
		ag.VolumeFiles["shop_pgwal"] = map[string][]byte{"000001": []byte("wal")}
		ag.Volumes["shop_pgwal"] = 3
		ag.Containers = []agent.Container{web, pg}
		ag.ExecScripts["pg"] = fake.ExecScript{Output: "CREATE TABLE marker;"}
		rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
		if err != nil {
			t.Fatal(err)
		}
		vols := DecodeVolumes(rec.Volumes)
		if v := volumeByKey(t, vols, "pgdata"); v.Status != agent.VolumeSkipped {
			t.Errorf("pgdata = %+v, want skipped", v)
		}
		if v := volumeByKey(t, vols, "pgwal"); v.Status != agent.VolumeIncluded {
			t.Errorf("pgwal = %+v, want included: the dump does not cover it", v)
		}
	})

	t.Run("no dump", func(t *testing.T) {
		s, ag, _ := newRunEnv(t)
		volumeProject(ag)
		stopped := pg
		stopped.State = "exited"
		ag.Containers = []agent.Container{stopped}
		rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
		if err != nil {
			t.Fatal(err)
		}
		vols := DecodeVolumes(rec.Volumes)
		v := volumeByKey(t, vols, "pgdata")
		if v.Status != agent.VolumeIncluded || !strings.Contains(v.Note, "database service db had no dump") {
			t.Fatalf("pgdata = %+v, want its files copied with a note", v)
		}
		if up := volumeByKey(t, vols, "uploads"); up.Note != "" {
			t.Fatalf("uploads note = %q, want none with nothing running", up.Note)
		}
		if _, ok := ag.Archives[rec.Path][".windlass/volumes/pgdata/PG_VERSION"]; !ok {
			t.Fatal("pgdata is not in the archive")
		}
	})

	t.Run("copy fails", func(t *testing.T) {
		s, ag, _ := newRunEnv(t)
		volumeProject(ag)
		ag.VolumeBroken["shop_uploads"] = "a.jpg changed while it was copied"
		rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Status != "done" {
			t.Fatalf("status = %s; a volume that failed must not fail the backup", rec.Status)
		}
		if v := volumeByKey(t, DecodeVolumes(rec.Volumes), "uploads"); v.Status != agent.VolumeFailed || v.Reason != "a.jpg changed while it was copied" {
			t.Fatalf("uploads = %+v", v)
		}
	})

	t.Run("no room", func(t *testing.T) {
		s, ag, _ := newRunEnv(t)
		volumeProject(ag)
		ag.Volumes["shop_uploads"] = 200 << 30
		rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
		if err == nil || !strings.Contains(err.Error(), "not enough disk space") {
			t.Fatalf("run = %+v, %v; want a refusal for space", rec, err)
		}
		if len(ag.Archives) != 0 {
			t.Fatal("an archive was written")
		}
	})

	t.Run("no volumes", func(t *testing.T) {
		s, ag, _ := newRunEnv(t)
		ag.ProjectsFree = 0 // a backup without volumes is not checked for room, as before
		rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
		if err != nil || rec.Volumes != "" {
			t.Fatalf("run = %q, %v", rec.Volumes, err)
		}
	})

	t.Run("compose unreadable", func(t *testing.T) {
		s, ag, _ := newRunEnv(t)
		ag.Fail["compose.config"] = errors.New("yaml: line 3")
		rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
		if err != nil {
			t.Fatal(err)
		}
		vols := DecodeVolumes(rec.Volumes)
		if len(vols) != 1 || vols[0].Status != agent.VolumeFailed || !strings.Contains(vols[0].Reason, "yaml: line 3") {
			t.Fatalf("volumes = %+v", vols)
		}
	})
}

// A restore puts back only the volumes asked for, and refuses one the
// backup did not copy whole before touching anything.
func TestRestoreVolumes(t *testing.T) {
	ctx := context.Background()
	s, ag, _ := newRunEnv(t)
	volumeProject(ag)
	ag.VolumeBroken["shop_cache"] = "c changed"
	rec, err := s.Run(ctx, "shop", "manual", "local", false)
	if err != nil {
		t.Fatal(err)
	}
	ag.VolumeFiles["shop_uploads"] = map[string][]byte{"b.jpg": []byte("new")}
	ag.VolumeFiles["shop_pgdata"] = map[string][]byte{"PG_VERSION": []byte("18\n")}

	for _, bad := range [][]string{{"cache"}, {"shared"}, {"nope"}} {
		if err := s.Restore(ctx, "shop", rec.ID, bad, ""); !errors.Is(err, ErrBadRestore) {
			t.Errorf("restore %v = %v, want ErrBadRestore", bad, err)
		}
	}
	if len(ag.RestoredVolumes) != 0 {
		t.Fatalf("restored %v after refusals", ag.RestoredVolumes)
	}
	if err := s.Restore(ctx, "shop", rec.ID, []string{"uploads"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := ag.VolumeFiles["shop_uploads"]; len(got) != 1 || string(got["a.jpg"]) != "image" {
		t.Fatalf("uploads = %v", got)
	}
	if string(ag.VolumeFiles["shop_pgdata"]["PG_VERSION"]) != "18\n" {
		t.Fatal("a volume not asked for was put back")
	}
	if _, ok := ag.Files["shop"][".windlass/volumes/uploads/a.jpg"]; ok {
		t.Fatal("a volume's file reached the project")
	}
}

func TestSkipVolumesSetting(t *testing.T) {
	ctx := context.Background()
	s, _, q := newRunEnv(t)
	if err := s.SetSkipVolumes(ctx, "shop", []string{"../x"}); err == nil {
		t.Fatal("a bad key passed")
	}
	if err := s.SetSkipVolumes(ctx, "shop", []string{"cache", "logs", "cache"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.projects.Get(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	sched, err := q.GetBackupSchedule(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if sched.SkipVolumes != `["cache","logs"]` || sched.Enabled != 0 {
		t.Fatalf("schedule = %+v; the opt-out must not turn the schedule on", sched)
	}
	if err := s.SetSkipVolumes(ctx, "shop", nil); err != nil {
		t.Fatal(err)
	}
	if sched, _ := q.GetBackupSchedule(ctx, p.ID); sched.SkipVolumes != "" {
		t.Fatalf("skip_volumes = %q, want empty", sched.SkipVolumes)
	}
}

func TestMergeVolumes(t *testing.T) {
	planned := []agent.VolumeResult{
		{Key: "a", Note: "copied while web ran"},
		{Key: "b", Status: agent.VolumeSkipped, Reason: "external"},
		{Key: "c"},
	}
	got := mergeVolumes([]agent.VolumeResult{{Key: "a", Status: agent.VolumeIncluded, Size: 9}}, planned)
	if got[0].Status != agent.VolumeIncluded || got[0].Size != 9 || got[0].Note != "copied while web ran" {
		t.Fatalf("a = %+v", got[0])
	}
	if got[1].Reason != "external" || got[2].Status != agent.VolumeFailed {
		t.Fatalf("merged = %+v", got)
	}
	if encodeVolumes([]agent.VolumeResult{{Key: "x"}}) != "" {
		t.Fatal("an unsettled volume was stored")
	}
}

// Retention keeps the newest whole copy of a volume every kept backup
// failed to copy, and deletes the rest as before.
func TestPruneableKeepsLastWholeVolume(t *testing.T) {
	row := func(id int64, vols ...agent.VolumeResult) db.Backup {
		return db.Backup{ID: id, Volumes: encodeVolumes(vols)}
	}
	ok := agent.VolumeResult{Key: "uploads", Status: agent.VolumeIncluded}
	bad := agent.VolumeResult{Key: "uploads", Status: agent.VolumeFailed, Reason: "changed"}
	ids := func(rows []db.Backup) []int64 {
		var out []int64
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	cases := []struct {
		name string
		rows []db.Backup
		keep int64
		want []int64
	}{
		{"all whole", []db.Backup{row(5, ok), row(4, ok), row(3, ok)}, 1, []int64{4, 3}},
		{"kept ones failed", []db.Backup{row(5, bad), row(4, bad), row(3, ok), row(2, ok)}, 2, []int64{2}},
		{"one kept whole", []db.Backup{row(5, bad), row(4, ok), row(3, ok)}, 2, []int64{3}},
		{"no whole copy left", []db.Backup{row(5, bad), row(4, bad), row(3, bad)}, 1, []int64{4, 3}},
		{"no volumes", []db.Backup{row(5), row(4), row(3)}, 1, []int64{4, 3}},
		{"config unreadable", []db.Backup{row(5, agent.VolumeResult{Status: agent.VolumeFailed, Reason: "no compose"}), row(4, ok), row(3, ok)}, 1, []int64{3}},
		{"under the count", []db.Backup{row(5, bad)}, 2, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ids(pruneable(c.rows, c.keep)); !slices.Equal(got, c.want) {
				t.Fatalf("pruned %v, want %v", got, c.want)
			}
		})
	}
}

func TestFormatBytesMatchesTheUI(t *testing.T) {
	for b, want := range map[uint64]string{
		0:               "0 B",
		512:             "512 B",
		1536:            "1.5 KiB",
		512 << 20:       "512 MiB",
		3 << 29:         "1.5 GiB",
		17 << 29:        "8.5 GiB",
		150 << 30:       "150 GiB",
		2057 << 30 / 10: "206 GiB",
		1280:            "1.3 KiB",
		201 << 29:       "101 GiB",
		2 << 40:         "2.0 TiB",
		2048 << 40:      "2048 TiB",
	} {
		if got := formatBytes(b); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", b, got, want)
		}
	}
}
