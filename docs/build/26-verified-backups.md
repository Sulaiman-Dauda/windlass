# 26 Verified backups

Status: built 30/11/2026 on `feat/verified-restore`. U3 of the v0.64 plan (B3).

## Goal

A backup can prove its database dump restores. The dump is loaded into a throwaway copy of
the database, made from the live container's image and environment with no network, no
mounts and a memory limit, and the tables and rows are counted. The result goes on the
backup: verified, unverified, not_run or nothing. Unverified and not_run show under Needs
you and alert as `backup_unverified`. Each archive's SHA-256 is recorded, and a restore
refuses an archive whose hash differs.

## Touches

- `migrations/0017_backup_verify.sql`: `backups.verify_status`, `verify_detail`,
  `verify_tables`, `verify_rows`, `sha256`; `backup_schedules.verify`,
  `verify_attempted_at`. Plain ADD COLUMN.
- `internal/agent/agent.go`, `local/scratch.go`, `local/archive.go`, `fake/fake.go`:
  `StartScratch`, `RemoveScratch`, `OpenArchive`, `ArchiveSHA256`, `ArchiveInfo.SHA256`.
  Scratch containers carry `windlass.helper=verify`; ones a crash left are removed after 6
  hours, and RemoveScratch refuses any container without the label.
- `internal/store/queries/backups.sql`: `FinishBackup` writes the check and hash;
  `ListLatestVerifyProblems` for Needs you; `SetVerifyAttempt` writes
  `backup_schedules.verify_attempted_at` for the weekly rule.
- `internal/dbdetect/dbdetect.go`: `TableCommands` (catalog only), `CountCommands`,
  `DumpTrailers`.
- `internal/backups/verify.go`, `service.go`: the check, `Run(..., verify)`, the weekly
  schedule rule, the hash check in `Restore` before the deploy hold.
- `internal/attention`, `internal/notify`, `internal/alerts`: `backup_unverified`.
- `internal/api/backups.go`, `api.go`: `verify` on create and schedule,
  `/system/backups/settings` for `backups_verify_memory_mb`.
- `internal/mcp`: `verify_detail` is scrubbed like the other error fields.
- `web/src`: Backups tab row line, **Back up and verify**, schedule select; Settings,
  Backups memory field; alert label and icon.
- `api/openapi.yaml`, `docs/backups-and-restore.md`, `docs/alerts.md`.

## Risk and rollback

The check only reads the live database's catalog; the load goes into the throwaway. A
failed or skipped check never fails the backup. The dump spool is plain on disk while the
check runs, as it already was while the archive was written. Migration 0017 is forward
only; an older binary ignores the new columns, so rollback is the previous binary.

Known limits: a Postgres dump that grants to roles the image does not make fails the load.
The throwaway runs whatever the live image's entrypoint does, under the memory limit.

## Done when

`make test` passes with `TestVerifyDump`, `TestVerifyNothingToCheck`,
`TestRestoreRefusesAChangedArchive`, `TestVerifyDue`, `TestBackupUnverified` and
`TestBackupVerifySettings`; `make test-integration` passes `TestDumpDatabaseRealContainers`, which now loads each dump
of Postgres, Postgres with SCRAM, MySQL 8.4 and MariaDB 11 into a throwaway, expects it
verified, expects a dump cut to two thirds refused, and expects no throwaway left; a
fresh-context review has read the diff.

Found on real containers: an empty MySQL 8.4 was killed for memory at 512 MiB, which the
first draft reported as a dump that did not load. The default is now 1024 MiB, and a
throwaway that stops mid-load reports not_run.

The fresh-context review found seven defects, all fixed before the PR: no disk check before
the load (now twice the dump plus 1 GiB on Docker's disk), the Postgres table list without
`ON_ERROR_STOP` (an error read as zero live tables), a spool read error reported as a cut
dump, quoted row values in the stored ERROR line (now blanked), MySQL's password warning
given as the reason, a Needs you row that never cleared once checks were turned off, and two
checks at once both passing the memory check (now one at a time).

A Fable 5.2 review of v0.64 found five more, fixed on this branch: a quoted value holding its
own quote, as O'Brien does, left part of it in the reason (now blanked from the first quote to
the last); a load with no ERROR line stored a raw output line that could hold row values (now
a fixed text); the weekly rule measured from the last check's finish and lost its place when
retention pruned that backup, so weekly checked every 14 days and daily every 8 (now the
schedule keeps the checked backup's start, due 7 days less an hour later); the memory and disk
guards let the check run when they could not read the server (now it does not run); and a
check stopped with its backup said it took longer than an hour (now it says it was stopped).

A fresh-context review of those fixes found four more, fixed with tests. The word ERROR inside
a row value counted as the error line, and the last 4 KiB of output can begin partway through
a row, so the mark must now start the line. A check stopped while it counted or read the
server got that step's error, not "stopped". A tick read the clock once, so a schedule behind
a long backup in the same tick compared a time hours old with the check's real start and could
slip a day. A memory reading with none used or none free, as a broken /proc/meminfo gives, let
the check run or blamed the server; both now count as a reading that failed.
