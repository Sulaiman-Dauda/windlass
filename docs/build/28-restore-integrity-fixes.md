# 28 Restore integrity fixes

Status: built 30/11/2026 on `fix/restore-integrity`, off main 39003f7. Batch A of the v0.64
review (Fable 5.2 passes over #181, #185, #186 and #187), before the release.

## Goal

A restore neither accepts a damaged archive nor deletes or misplaces data it was not given,
and retention never prunes the last whole copy of a volume.

1. The gzip stream is read to its end, so its checksum is checked before anything moves.
2. A directory or regular file another user owns goes through the Docker helper even when
   Windlass can read it (WordPress uploads at uid 33, Redis `/data`), so it comes back with
   its owner. The helper starts on the first such path; where it cannot run, those paths are
   archived as plain files, as before.
3. A path a container owns, or Windlass cannot read, that the archive does not hold at all
   (not a file in it, not an owned entry, not under a path it left out) is kept from the
   live project like a left-out path, rather than replaced under a running container.
4. A failed volume with no key, from a compose file that could not be read, makes retention
   hold a whole copy of every volume.
5. A volume restore refuses a volume a stopped container of another project mounts, or that
   is labelled, in the archive or in Docker, for another project.
6. With a dump, only the volume holding the database's data dir is "covered by the dump";
   the database service's other volumes are copied.
7. A restore that fails drops the deploy waiting on it and publishes
   `deployment.waiting_failed`, rather than deploying onto a part-restored project.
8. Files and directories keep their modes, whatever the umask.

## Touches

- `internal/agent/local/archive.go`: gzip drain, foreign-owner walk, `ownedNotInArchive`,
  file and directory modes.
- `internal/agent/local/volumes.go`: `volumeClaimed`, `volumeUsers` with the project.
- `internal/backups/service.go`, `volumes.go`: retention, the dump's volume, the hold result.
- `internal/deploy/hold.go`: `release(restored bool)`.
- `docs/backups-and-restore.md`.

## Risk and rollback

No migration and no archive format change. Behaviour changes: a restore of a non-writable
directory now needs the helper next time, as a live one already does; a stopped container of
another project, or an unlabelled one, now blocks a volume restore; a failed restore drops a
waiting deploy. An archive taken before #171 that holds a container-owned directory as plain
files still replaces it; only archives that lack the path are covered by 3. Rollback is the
previous binary.

## Done when

`make test` passes with `TestRestoreRefusesADamagedArchive`, `TestRestoreKeepsModes`,
`TestOwnedNotInArchive`, `TestPruneableKeepsLastWholeVolume`, `TestBackupChoosesVolumes` and
`TestFailedRestoreDropsTheWaitingDeploy`, each shown failing without its fix, and CI's
integration job passes `TestReadableForeignFilesKeepTheirOwnerRealDocker`,
`TestRestoreKeepsOwnedPathsTheBackupLacksRealDocker` and
`TestRestoreRefusesAnotherProjectsVolumeRealDocker`.

A fresh-context review found five more, fixed here. A database added inside a container's
folder that the backup holds was deleted, because the check stopped at that folder; it now
looks inside. The check kept every file a container wrote since the backup, so a restore
after a break-in kept a planted file; only folders are kept now, since that is what a
database writes to. A folder archived without write access, with its mode set before the
volumes went back, stopped a failed restore moving kept paths back out; modes are now set
just before the swap and opened again on a failure. A link in the restored files on the way
to a live path was followed, so the path counted as held and was deleted; each folder on the
way is now checked. The message for a dropped deploy now allows that a refused restore
changed nothing. `TestOwnedNotInArchiveFollowsNoLink` and
`TestRestoreSwapFailurePutsPathsBackFromReadOnlyDir` each fail without their fix;
`TestRestoreLooksInsideHeldOwnedDirRealDocker` runs in CI's integration job.
