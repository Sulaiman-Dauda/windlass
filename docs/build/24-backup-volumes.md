# 24 Named volumes in backups

Status: built 30/11/2026 on `feat/backup-volumes`. Unit U1 of the v0.64 plan, after 23.
Two fresh reviews, one of the first commit and one of the fixes; the fixes are in the
second and third commits.

## Goal

A backup copies each named volume of the project's compose file, with owners, modes and
links, and says for each whether it went in whole, was left out and why, or failed. A
restore puts back the volumes the user picks, only while no container uses them, and leaves
a volume as it was if anything fails.

## Touches

- `internal/agent/local/volumes.go`: copy a volume out through a read-only helper into the
  archive under `.windlass/volumes/<key>/`; a broken stream pads the file and fails that
  volume alone. Restore: plan from the manifest, refuse a volume a container uses or one
  holding a `.windlass-replaced-*` directory, move the old contents aside, copy in, read the
  copy back and compare, then drop the old contents or put them back.
- `internal/agent/local/archive.go`, `helper.go`: volume entries kept out of the project
  extract, manifest version 3 with the volumes, and a helper wait that also reads the
  container's state.
- `internal/backups/volumes.go`, `service.go`: which volumes go in, the free space check, the
  per-volume opt-out, a 4 hour limit on a scheduled run, and retention that keeps a failing
  volume's last whole copy.
- `internal/backups/s3.go`: multipart upload above 5 GiB.
- `migrations/0016_backup_volumes.sql`, `internal/store/queries/backups.sql`:
  `backups.volumes` and `backup_schedules.skip_volumes`.
- `internal/attention/attention.go`: a failed volume shows under Needs you.
- `api/openapi.yaml`, `internal/api/backups.go`, `internal/mcp/tools.go`,
  `web/src/components/BackupsTab.tsx`: volumes on each backup, the restore body and dialog,
  and the schedule's opt-outs.
- `docs/backups-and-restore.md`.

## Risk and rollback

The migration only adds two columns with empty defaults, which an older binary ignores, so a
rollback is the previous binary. An older binary does not know `.windlass/volumes`: restoring
a backup made by this one writes each volume's copy into the project as files under
`.windlass/volumes/`, and its later backups archive them as project files. Nothing is lost,
but the project grows by its volumes. After a rollback, restore backups made before the
upgrade, or delete that directory after restoring. That path is not tested.

## Done when

The unit tests and the integration job on real Docker pass, including
`TestVolumeRoundTripRealDocker`, which skips on a Podman laptop once it has shown that the
refused copy left the volume as it was.
