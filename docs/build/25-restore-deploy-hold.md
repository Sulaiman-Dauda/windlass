# 25 Restores hold deploys back

Status: built 30/11/2026 on `feat/restore-deploy-lock`, on top of 24. Follow-up to U1 of
the v0.64 plan, before the release.

## Goal

A restore and anything that starts the same project's services never overlap. While a
restore changes a project, a deploy or a push waits and starts when it ends; a rollback, a
promotion to it, a staging seeded from it, Start and Restart are refused. A restore does not
begin while the project is deploying, starting or restarting, or a staging copies its data.

A fresh Opus review found a staging seed already queued could still copy mid-restore, a
staging recreate that deleted the old staging before being refused, and two wrong statuses;
all are fixed in the second commit.

## Touches

- `internal/deploy/hold.go`: `HoldForRestore` and `BeginStart`, kept under the `queueMu`
  that deploys already take, so the check and the start cannot interleave.
- `internal/deploy/pipeline.go`, `promote.go`, `queue.go`: refuse or queue while held; a
  release starts the waiting deploy.
- `internal/store/queries/jobs.sql`: `CountActiveSeeds`, the queued or running deploy jobs
  whose payload copies from a project; read only, no migration.
- `internal/staging/recreate.go`: refuse before deleting the old staging while live restores.
- `internal/backups/service.go`: the restore takes the hold after any S3 download and
  releases it when the restore returns.
- `internal/api/deployments.go`, `backups.go`, `git.go`, `staging.go`, `cmd/windlass/main.go`:
  409s and the wiring.
- `api/openapi.yaml`, `docs/backups-and-restore.md`, `docs/deployments.md`.

## Risk and rollback

No migration; the hold lives in memory, so a restart clears it. A release that never ran
would stop the project's deploys until Windlass restarts; it is deferred straight after the
hold is taken. Rollback is the previous binary.

## Done when

`make test` passes with `TestRestoreHoldStopsDeploys`, `TestRestoreHoldWaitsForNothingRunning`
and `TestRestoreHoldsDeploys`, and a local run shows a deploy during a restore waiting and
starting after it, Start refused with 409, and a restore during a deploy refused with 409.
