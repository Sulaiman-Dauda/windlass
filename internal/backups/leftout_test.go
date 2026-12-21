package backups

import (
	"context"
	"testing"

	"github.com/windlass-dev/windlass/internal/agent"
	"github.com/windlass-dev/windlass/internal/agent/fake"
	"github.com/windlass-dev/windlass/internal/store/db"
)

// The databases a Postgres dump leaves out are recorded with the backup, and
// failing to list them costs only the record.
func TestBackupRecordsTheDatabasesItLeavesOut(t *testing.T) {
	for _, tt := range []struct {
		name   string
		others fake.ExecScript
		want   string
	}{
		{"two others", fake.ExecScript{Output: "analytics\nodd name\n"}, "analytics\nodd name"},
		{"none", fake.ExecScript{Output: "\n"}, ""},
		{"listing fails", fake.ExecScript{Exit: 2}, ""},
		{"listing fails part way", fake.ExecScript{Output: "analytics\n", Exit: 2}, "analytics"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, ag, q := newRunEnv(t)
			e := newVerifyEnv()
			e.others = tt.others
			e.install(ag)
			rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
			if err != nil {
				t.Fatal(err)
			}
			row, err := q.GetBackup(context.Background(), db.GetBackupParams{Name: "shop", ID: rec.ID})
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []string{rec.DatabasesLeftOut, row.DatabasesLeftOut} {
				if got != tt.want {
					t.Errorf("databases_left_out = %q, want %q", got, tt.want)
				}
			}
			if row.Status != "done" || row.DbDump.String != dumpIncluded {
				t.Errorf("status %q, dump %q", row.Status, row.DbDump.String)
			}
		})
	}
}

// mysqldump takes every database, so there is nothing to list.
func TestMySQLLeavesNoDatabaseOut(t *testing.T) {
	s, ag, _ := newRunEnv(t)
	ag.Containers = []agent.Container{{ID: "my", Name: "shop-db-1", ComposeProject: "shop", ComposeService: "db", Image: "mysql:9", State: "running"}}
	ag.ExecScripts["my"] = fake.ExecScript{Output: "CREATE TABLE marker;"}
	rec, err := s.Run(context.Background(), "shop", "manual", "local", false)
	if err != nil {
		t.Fatal(err)
	}
	if rec.DbDump.String != dumpIncluded || rec.DatabasesLeftOut != "" {
		t.Errorf("dump %q, left out %q", rec.DbDump.String, rec.DatabasesLeftOut)
	}
}
