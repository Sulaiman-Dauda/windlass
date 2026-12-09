# 29 v0.65 small fixes

Status: built 09/12/2026 on `fix/v065-small`, five items of #193, approved by Pablo on
09/12/2026. Not part of the MCP scaffold. One commit per item.

## Touches

- `internal/attention/`
- `internal/api/preflight.go`
- `internal/agent/local/compose.go`
- `internal/agent/local/compose_test.go`
- `internal/deploy/drift.go`
- `internal/auth/middleware.go`
- `internal/auth/middleware_test.go`
- `internal/backups/service.go`
- `internal/backups/verify_test.go`
- `internal/store/queries/backups.sql`
- `internal/store/db/backups.sql.go`
- `internal/alerts/`

## Fills

1. Sizes (#166): `attention.FormatBytes` follows `web/src/ui/format.ts`; Needs you's disk row
   and the install checks' disk check use it in place of two `gib` helpers.
2. Env-file drift (#178): `UnmatchedHashes` returns an error when
   `config --no-env-resolution` fails on Compose v2.35.0 or later. Drift logs it as a warning
   and fails, so Needs you skips the project and the drift notice stays hidden. Older Compose
   without the flag still reports none.
3. Quoted session cookie (#183): the middleware ignores a session cookie whose value was
   double-quoted (`http.Cookie.Quoted`). API tokens are unchanged.
4. Skipped schedule (#180): on `ErrBackupInProgress` the tick puts `last_run_at` back with the
   new `SetScheduleRun` query, NULL when it had none, so the next tick retries.
5. Alert latency (#180): alerts invalidate Needs you and sweep on `backup.failed` and
   `backup.done`; done counts because a done backup missing its dump or a volume raises
   backup_failed too.

6. From review: alert recovery needs the first miss to be half a sweep interval old as well as
   two missed sweeps, so an event sweep seconds after a ticker sweep cannot clear an incident.

## Risk

Auth: item 3 only refuses a value browsers never send. Data: item 4 writes one column of one
schedule row, back to the value it read in the same tick. No migration.

## Done when

Each item has a test that fails with its fix reverted; `make test`, `make lint`, `go vet`,
CI's new-lines golangci-lint and `scaffold-check` pass.
