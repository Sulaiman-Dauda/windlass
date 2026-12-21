# 39 Databases a dump leaves out

Status: built 21/12/2026 on `v066/postgres-other-dbs` for v0.66, the warning in issue 192.
Dumping the other databases stays open there. The MCP scaffold's locked surface is not touched.

## Touches

- `api/openapi.yaml`
- `docs/backups-and-restore.md`
- `docs/build/39-databases-left-out.md`
- `internal/api/backups.go`
- `internal/api/backups_test.go`
- `internal/backups/integration_test.go`
- `internal/backups/leftout_test.go`
- `internal/backups/service.go`
- `internal/backups/verify_test.go`
- `internal/dbdetect/dbdetect.go`
- `internal/store/db/backups.sql.go`
- `internal/store/db/models.go`
- `internal/store/queries/backups.sql`
- `docs/build/35-mcp-output-data.md`
- `docs/mcp.md`
- `internal/mcp/output_data_test.go`
- `internal/mcp/protocol.go`
- `internal/mcp/tools.go`
- `migrations/0020_backup_databases_left_out.sql`
- `web/src/components/BackupsTab.test.tsx`
- `web/src/components/BackupsTab.tsx`

## Fills

- `internal/dbdetect`: `OtherDatabasesCommands` lists a Postgres server's databases other
  than the one `DumpCommands` writes.
- `internal/backups`: after a dump, `otherDatabases` runs it in the same container and
  stores the names in `backups.databases_left_out`.
- The API gives them as `databases_left_out`. The Backups tab names them and shows **Some
  databases left out** in place of **Complete**.

## Decisions

- Warning only. The backup still succeeds, and no alert is sent.
- Templates are never listed. The default `postgres` database is listed only when it holds a
  table that no extension made, or every install would warn.
- A listing that fails, or takes over 30 seconds, is logged and the backup carries on. Names
  already listed are kept, so failing to read `postgres` does not hide the others.
- The names are app text to an MCP agent, and the server's instructions say so.
- MySQL and MariaDB have no command, because their dump takes every database.

## Risk

One or two catalog reads in the database container after each dump. A new column with a
default, which an older binary ignores.

## Done when

The integration test lists two extra databases on real Postgres, with trust and with password
authentication, a `postgres` that holds a table in the second, and none on MySQL. `go vet`, `go test -race`, `make lint`, `npm run build`,
web tests and `scaffold-check` pass.
