# 38 Crash sweep

Status: built 21/12/2026 on `v066/crash-sweep` for v0.66, the safe half of issue 191. Not part
of the MCP scaffold.

## Touches

- `cmd/windlass/main.go`
- `docs/backups-and-restore.md`
- `docs/build/38-crash-sweep.md`
- `internal/agent/agent.go`
- `internal/agent/fake/fake.go`
- `internal/agent/local/archive.go`
- `internal/agent/local/archive_test.go`
- `internal/agent/local/scratch.go`
- `internal/agent/local/sweep_test.go`
- `internal/backups/encrypt_integration_test.go`
- `internal/backups/service.go`
- `internal/backups/service_test.go`
- `internal/cleanup/helpers.go`
- `internal/cleanup/helpers_test.go`

## Fills

- `internal/agent/local`: `removeLeftovers(true)`, run by `local.New`, removes every regular
  `.windlass-` file in the backups directory whatever its age, and logs each one. Before a
  spool the 6 hour guard stays.
- `internal/backups`: a restore's download from S3 is named `.windlass-download-`, so the
  sweep covers it.
- `internal/agent`: `DockerAgent.RemoveHelpers(ctx, before)` force-removes containers
  labelled `windlass.helper` made before a time.
- `internal/cleanup`: `SweepHelpers` calls it at startup for containers over 6 hours old,
  and 6 hours later for any made before the start.

## Decisions

- Files go whatever their age because the data directory's lock is held before `local.New`
  runs, so no second panel is using them. The lock does not cover a `WINDLASS_PROJECTS` outside
  the data directory: two panels whose projects directories share a parent share its backups
  directory, and one starting fails the other's running job. No finished backup is touched.
  Containers keep a 6 hour guard, since another
  Windlass on the same Docker leaves the same label and nothing says whose a container is.
- The sweep runs beside startup, so Docker being slow or down never holds the panel up.
- Only a scratch database's anonymous volumes go with it. The other helpers mount a
  project's volumes.
- Restore folders (`.windlass-restore-`, `.windlass-replaced-`, `.windlass-carry-`) are never
  touched: one can hold the only copy of live data.
- Downloads left by earlier versions are named `restore-<archive>` and are not removed, since a
  project may be called `restore-something` and its real backups start the same way.

## Risk

It deletes files and containers. The file rule needs the prefix, a regular file and the
backups directory itself; the container rule needs the label and the age, checked again
after Docker's own filter.

## Done when

Each guard has a test that fails without it. `go vet`, `go test -race`, `make lint` and
`scaffold-check` pass.
