# 19 Restore integrity

Status: built 29/11/2026 on `fix/restore-integrity` (v0.64 R0). No MCP surface: restore
already refuses tokens. Numbered 19 beside `19-backup-failed.md` (#180); whichever merges
second takes 20.

## Goal

A restore gives back every file the backup holds, whole, or changes nothing. Before this a
file over 2 GiB came back cut to 2 GiB with no error, symlinks were archived without their
targets and dropped, and a restore that could not delete a file left the project half gone.

## Fills

- `internal/agent/local/archive.go`: links archived with their targets; sockets, pipes and
  devices skipped (a socket failed the whole backup). Extraction goes through a root on the
  staging dir, each file copied for exactly its size, links made last. The old dir is checked
  for files this process cannot delete, then moved aside, the staging dir put in place, and
  only then the old one deleted.
- `internal/agent`: `ErrRestoreLeftover` for a restore in place whose old files did not all
  go (a race past the check); the service logs it and counts the restore as done.
- `internal/backups`: restore takes the per-project backup lock.
- `internal/api/backups.go`: 409 when the lock is held. `api/openapi.yaml`.
- Docs: `docs/backups-and-restore.md`.

## Decisions

- Links come back exactly as archived, absolute ones included. A tampered archive's
  compose file can already mount any host path, so a link grants nothing more, and no entry
  is written through one. The staging copy (10) skips outside links because a staging copy
  must not reach live data; a restore gives back what was there.
- Undeletable files stop the restore rather than being moved aside: the next deploy would
  start that database on an empty directory. U0 (#174) makes them restorable. The check
  covers directories it cannot write, another user's file in a sticky directory, and mounts
  (from mountinfo, since a bind mount of the same filesystem keeps its device). An immutable
  file gets past it and is logged as `ErrRestoreLeftover`; the API still answers 204.
- A tampered archive with a link inside another link, or two links of one name, is refused,
  so links come back exactly as archived.
- A scheduled backup skipped because a restore holds the lock is logged.
- Restore still leaves running containers alone (backups-and-restore.md promises it).
- `.windlass/volumes` and a manifest version wait for U1, which creates them.

## Done means

`make test`, `make lint`, `make test-integration`; each new test fails on main's code apart
from the short-file, link-escape and duplicate-link guards; a 2,148,532,224-byte file
round trips whole (main returns 2,147,483,648 bytes and no error), run by hand since it
needs 4 GiB of disk; the sticky and mount checks proven by hand under `podman unshare`.
Rule 12 review before it leaves draft.
