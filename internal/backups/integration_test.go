//go:build integration

package backups

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windlass-dev/windlass/internal/agent/local"
	"github.com/windlass-dev/windlass/internal/store"
	"github.com/windlass-dev/windlass/internal/store/db"
	"github.com/windlass-dev/windlass/migrations"
)

// testQueries is an empty panel database, for the settings a check reads.
func testQueries(t *testing.T) *db.Queries {
	t.Helper()
	sqlDB, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := store.Migrate(sqlDB, migrations.FS); err != nil {
		t.Fatal(err)
	}
	return db.New(sqlDB)
}

// Each database writes its credentials in compose.yaml with no .env at all,
// the shape that used to produce backups without a dump (#42), and seeds a
// marker row the dump must contain.
var dumpStacks = map[string]string{
	"postgres": `services:
  db:
    image: postgres:17-alpine
    environment:
      POSTGRES_USER: app
      POSTGRES_PASSWORD: secret
      POSTGRES_DB: appdb
    volumes:
      - ./seed.sql:/docker-entrypoint-initdb.d/seed.sql:ro
    healthcheck:
      test: ["CMD", "pg_isready", "-h", "127.0.0.1", "-U", "app", "-d", "appdb"]
      interval: 1s
      retries: 120
`,
	// Password authentication even on the local socket, so the dump only
	// works if it passes the container's POSTGRES_PASSWORD.
	"postgres-scram": `services:
  db:
    image: postgres:17-alpine
    environment:
      POSTGRES_USER: app
      POSTGRES_PASSWORD: secret
      POSTGRES_DB: appdb
      POSTGRES_INITDB_ARGS: --auth-local=scram-sha-256 --auth-host=scram-sha-256
    volumes:
      - ./seed.sql:/docker-entrypoint-initdb.d/seed.sql:ro
    healthcheck:
      test: ["CMD", "pg_isready", "-h", "127.0.0.1", "-U", "app", "-d", "appdb"]
      interval: 1s
      retries: 120
`,
	"mysql": `services:
  db:
    image: mysql:8.4
    environment:
      MYSQL_ROOT_PASSWORD: secret
      MYSQL_DATABASE: appdb
    volumes:
      - ./seed.sql:/docker-entrypoint-initdb.d/seed.sql:ro
    healthcheck:
      test: ["CMD", "mysqladmin", "ping", "-h", "127.0.0.1", "-psecret"]
      interval: 1s
      retries: 180
`,
	"mariadb": `services:
  db:
    image: mariadb:11
    environment:
      MARIADB_ROOT_PASSWORD: secret
      MARIADB_DATABASE: appdb
    volumes:
      - ./seed.sql:/docker-entrypoint-initdb.d/seed.sql:ro
    healthcheck:
      test: ["CMD", "healthcheck.sh", "--connect", "--innodb_initialized"]
      interval: 1s
      retries: 180
`,
}

// A MySQL whose root password is not in the container's environment cannot be
// dumped. The backup must give up promptly rather than wait on a password
// prompt, so the file archive is still taken and the project lock released.
const mysqlWithoutRootPassword = `services:
  db:
    image: mysql:8.4
    environment:
      MYSQL_RANDOM_ROOT_PASSWORD: "yes"
    healthcheck:
      test: ["CMD", "mysqladmin", "ping", "-h", "127.0.0.1"]
      interval: 1s
      retries: 180
`

func TestDumpDatabaseGivesUpWithoutCredentials(t *testing.T) {
	ag, err := local.New(local.Config{ProjectsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{agent: ag, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	dir := t.TempDir()
	project := "windlass-inttest-dump-nopass"
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(mysqlWithoutRootPassword), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "compose", "-p", project, "down", "-v").Run() })
	up := exec.CommandContext(ctx, "docker", "compose", "-p", project, "up", "-d", "--wait")
	up.Dir = dir
	if out, err := up.CombinedOutput(); err != nil {
		t.Fatalf("compose up: %v: %s", err, out)
	}

	done := make(chan dumpResult, 1)
	go func() { done <- s.dumpDatabase(ctx, project) }()
	select {
	case res := <-done:
		if res.status != dumpFailed || res.path != "" {
			t.Fatalf("dump without credentials = %+v, want failed with no file", res)
		}
		if res.reason == "" {
			t.Fatal("failed dump recorded no reason")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("dump still waiting after 30s; it is stuck on a password prompt")
	}
}

// Each dump is also loaded into a throwaway copy of its database: the copy
// must count the seeded table and row, and a dump cut short must fail.
func TestDumpDatabaseRealContainers(t *testing.T) {
	ag, err := local.New(local.Config{ProjectsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{agent: ag, q: testQueries(t), logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	// Runs once every parallel subtest has finished.
	t.Cleanup(func() {
		list, err := exec.Command("docker", "ps", "-aq", "--filter", "label=windlass.helper=verify").Output()
		if err != nil || strings.TrimSpace(string(list)) != "" {
			t.Errorf("throwaway databases left behind: %q, %v", list, err)
		}
	})
	for name, compose := range dumpStacks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Checks take turns, so the last waits for the others.
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			defer cancel()

			dir := t.TempDir()
			project := "windlass-inttest-dump-" + name
			seed := "CREATE TABLE windlass_marker (note VARCHAR(40));\n" +
				"INSERT INTO windlass_marker VALUES ('backup-proof');\n"
			var leftOut []string
			if strings.HasPrefix(name, "postgres") {
				seed += "CREATE DATABASE \"odd name\";\nCREATE DATABASE analytics;\n"
				leftOut = []string{"analytics", "odd name"}
				if name == "postgres-scram" {
					// The default database counts once it has a table.
					seed += "\\connect postgres\nCREATE TABLE kept_here (n int);\n"
					leftOut = append(leftOut, "postgres")
				}
			} else {
				seed = "USE appdb;\n" + seed
			}
			for file, body := range map[string]string{"compose.yaml": compose, "seed.sql": seed} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			compose := func(args ...string) *exec.Cmd {
				return exec.CommandContext(ctx, "docker", append([]string{"compose", "-p", project}, args...)...)
			}
			down := compose("down", "-v")
			down.Dir = dir
			t.Cleanup(func() { _ = exec.Command("docker", "compose", "-p", project, "down", "-v").Run() })
			_ = down.Run()

			up := compose("up", "-d", "--wait")
			up.Dir = dir
			if out, err := up.CombinedOutput(); err != nil {
				t.Fatalf("compose up: %v: %s", err, out)
			}

			res := s.dumpDatabase(ctx, project)
			if res.status != dumpIncluded {
				t.Fatalf("no dump taken: %+v", res)
			}
			if !slices.Equal(res.leftOut, leftOut) {
				t.Errorf("databases left out = %q, want %q", res.leftOut, leftOut)
			}
			dump, err := os.ReadFile(res.path)
			if err != nil {
				t.Fatal(err)
			}
			v := s.verifyDump(ctx, project, res)
			if v.status != verifyOK || v.tables < 1 || v.rows < 1 {
				t.Fatalf("check of a good dump = %+v", v)
			}
			// Cut short: the end, with the line the tool writes last, is gone.
			if err := os.WriteFile(res.path, dump[:len(dump)*2/3], 0o600); err != nil {
				t.Fatal(err)
			}
			if v := s.verifyDump(ctx, project, res); v.status != verifyBad {
				t.Fatalf("check of a dump cut short = %+v", v)
			}
			if err := ag.FS().RemoveArchive(ctx, res.path); err != nil {
				t.Fatal(err)
			}
			text := string(dump)
			if !strings.Contains(text, "windlass_marker") || !strings.Contains(text, "backup-proof") {
				t.Fatalf("dump is missing the seeded row; first 400 bytes: %q", text[:min(400, len(text))])
			}
			if strings.ContainsRune(text, '\x00') {
				t.Fatal("dump contains NUL bytes, stream headers leaked into it")
			}
			if strings.Contains(text, "Using a password on the command line") {
				t.Fatal("stderr leaked into the dump")
			}
		})
	}
}
