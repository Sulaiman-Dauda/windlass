# 30 Interrupted backups at startup

Status: built 09/12/2026 on `fix/v065-pending`, step 3 of #191 only, approved by Pablo on
09/12/2026. Not part of the MCP scaffold.

## Touches

- `cmd/windlass/main.go`
- `internal/backups/service.go`
- `internal/backups/service_test.go`
- `internal/store/queries/backups.sql`
- `internal/store/db/backups.sql.go`

## Fills

- `internal/store/queries/backups.sql`: `FailInterruptedBackups` sets every `pending` backup
  row to `failed` with the error "the panel stopped during the backup" and a `finished_at`.
- `internal/backups/service.go`: `FailInterrupted` runs it and logs the count.
- `cmd/windlass/main.go`: called before `RunScheduler` and before the HTTP server, so no backup
  of the new run can be caught.

## Risk

Data: rows only, nothing deleted. Prune reads only `done` rows, so a row marked failed is never
pruned by this. The rest of #191 (removing leftover folders, containers and spool files)
deletes and is out of scope.

## Done when

A pending row becomes failed with that error and shows in `ListLatestBackupProblems`; a done
row is untouched; the agent is not called. `make test`, `make lint`, `go vet` and CI pass.
