# 23 Container-owned files

Status: built 30/11/2026 on `feat/container-owned-files` for #174. Unit U0 of the v0.64 plan.
Two fresh reviews; their fixes are in the second and third commits.

## Goal

Backup, restore and project delete work when a container owns files in the project, the
usual case being a database directory at uid 999, mode 0700. A database whose dump is in the
backup has its data binds left out and kept on restore. Every path left out is recorded and
shown.

## Touches

- `internal/agent/local/helper.go`: the Docker file helper. A pinned busybox container over
  one directory, no network, root, refused under rootless Docker or user namespaces, with a
  marker file read back before use.
- `internal/agent/local/archive.go`: owned entries copied out and in through the helper with
  their owners; the manifest of skipped paths; a restore that checks every kept path
  (`planCarry`) before moving any, moves within one directory (`shift`, `moveWithin`), and
  puts moved paths back on failure.
- `internal/agent/local/fs.go`: project delete refuses a mount before deleting, then removes
  what the panel cannot through the helper.
- `internal/backups/service.go`: the database service's data binds become skip paths when
  the dump is included.
- `migrations/0015_backup_skipped_paths.sql`, `internal/store/queries/backups.sql`:
  `backups.skipped_paths`, a JSON array of `{path, kind, reason}`.
- `api/openapi.yaml`, `internal/api/backups.go`, `web/src/components/BackupsTab.tsx`:
  `skipped_paths` on each backup, the row note, the **Some files left out** pill and the
  restore prompt.
- `docs/backups-and-restore.md`.

## Risk and rollback

The migration only adds a column with an empty default, which an older binary ignores, so a
rollback is the previous binary. How an older binary restores a backup made by this one is not
tested.

## Done when

The unit tests and the integration job on real Docker pass, including the three helper tests
that skip on a Podman laptop.
