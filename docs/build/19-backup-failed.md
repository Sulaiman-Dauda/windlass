# 19 Backup failed

Status: built 29/11/2026 on `feat/backup-failed-alert` (v0.64 U2). No MCP surface, as with
the rest of Needs you and alerts (17).

## Goal

A backup that fails, or finishes without the database dump it should hold, shows under
Needs you and sends one `backup_failed` alert at once. The recovery goes out when a later
backup finishes well.

## Fills

- `internal/store/queries/backups.sql`: `ListLatestBackupProblems`, each project's latest
  finished backup when it failed or its dump failed. A pending backup is not finished, so it
  neither clears nor hides the row.
- `internal/attention`: `KindBackupFailed`, an error row linking to the backups tab.
- `internal/notify`, `internal/alerts`: the `backup_failed` kind, swept with the other Needs
  you kinds, no debounce.
- Panel: the label in Settings, Alerts and the Needs you icon. Docs: `docs/alerts.md`.

## Touches

- `internal/store/queries/backups.sql`, `internal/store/db/`, `internal/attention/`,
  `internal/notify/notify.go`, `internal/alerts/`, `web/src/components/NeedsYou.tsx`,
  `web/src/components/AlertChannels.tsx`, `web/src/api/system.ts`, `docs/alerts.md`

## Decisions

- Staging copies are included: a backup somebody asked for that failed is worth saying,
  where a staging copy with no schedule (08) is not.
- A channel with an event filter picked before this does not get `backup_failed` until it is
  ticked. A channel with no filter gets it.
- Upgrading sends one alert for each project whose latest backup had already failed. That is
  still true, so it is not suppressed.

## Done means

`make test`, `make lint`, `tsc`, `vitest`, and the alert test fails with the sweep wiring
removed.
