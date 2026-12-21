-- name: CreateBackup :one
INSERT INTO backups (project_id, kind, destination) VALUES (?, ?, ?)
RETURNING *;

-- name: FinishBackup :exec
UPDATE backups
SET status = ?, path = ?, size = ?, error = ?, db_dump = ?, db_dump_error = ?, skipped_paths = ?, volumes = ?,
    verify_status = ?, verify_detail = ?, verify_tables = ?, verify_rows = ?, sha256 = ?,
    encrypted_to = ?, databases_left_out = ?,
    finished_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE id = ?;

-- name: FailInterruptedBackups :execrows
-- At startup, before any backup can run, a row still pending is one the
-- panel stopped in the middle of. Marked failed, it raises backup_failed
-- when it is the project's latest backup.
UPDATE backups
SET status = 'failed', error = 'the panel stopped during the backup',
    finished_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE status = 'pending';

-- name: GetBackup :one
SELECT b.* FROM backups b
JOIN projects p ON p.id = b.project_id
WHERE p.name = ? AND b.id = ?;

-- name: ListProjectBackups :many
SELECT b.* FROM backups b
JOIN projects p ON p.id = b.project_id
WHERE p.name = ?
ORDER BY b.id DESC
LIMIT 50;

-- name: ListBackupsForPrune :many
SELECT * FROM backups
WHERE project_id = ? AND status = 'done' AND destination = ?
ORDER BY id DESC;

-- name: DeleteBackup :exec
DELETE FROM backups WHERE id = ?;

-- name: UpsertBackupSchedule :exec
INSERT INTO backup_schedules (project_id, interval, destination, retention_count, enabled, verify)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(project_id) DO UPDATE SET
    interval = excluded.interval,
    destination = excluded.destination,
    retention_count = excluded.retention_count,
    enabled = excluded.enabled,
    verify = excluded.verify;

-- name: UpsertBackupScheduleWithSkipVolumes :exec
-- One write, so a schedule and its volume opt-outs change together or not
-- at all.
INSERT INTO backup_schedules (project_id, interval, destination, retention_count, enabled, verify, skip_volumes)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(project_id) DO UPDATE SET
    interval = excluded.interval,
    destination = excluded.destination,
    retention_count = excluded.retention_count,
    enabled = excluded.enabled,
    verify = excluded.verify,
    skip_volumes = excluded.skip_volumes;

-- name: SetBackupScheduleSkipVolumes :exec
-- The schedule row is made with the defaults when there is none, so a
-- project can leave volumes out before it has a schedule.
INSERT INTO backup_schedules (project_id, interval, destination, retention_count, enabled, skip_volumes)
VALUES (?, 'daily', 'local', 7, 0, ?)
ON CONFLICT(project_id) DO UPDATE SET skip_volumes = excluded.skip_volumes;

-- name: GetBackupSchedule :one
SELECT * FROM backup_schedules WHERE project_id = ?;

-- name: ListDueSchedules :many
SELECT s.*, p.name AS project_name
FROM backup_schedules s
JOIN projects p ON p.id = s.project_id
WHERE s.enabled = 1;

-- name: TouchScheduleRun :exec
UPDATE backup_schedules
SET last_run_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE id = ?;

-- name: SetScheduleRun :exec
-- Puts a schedule's last run back, NULL when it had none, after a run that
-- never started, so the next tick tries again.
UPDATE backup_schedules
SET last_run_at = sqlc.narg(last_run_at)
WHERE id = sqlc.arg(id);

-- name: ListLatestBackupProblems :many
-- Projects whose most recent finished backup failed, finished without the
-- database dump it should hold, or could not copy a volume whole. A backup still running does not count,
-- so the row stays until a later one finishes well.
SELECT p.name AS project_name, b.id, b.kind, b.status, b.error, b.db_dump, b.db_dump_error,
    b.volumes, b.finished_at
FROM projects p
JOIN backups b ON b.id = (
    SELECT l.id FROM backups l
    WHERE l.project_id = p.id AND l.status IN ('done', 'failed')
    ORDER BY l.id DESC LIMIT 1
)
WHERE b.status = 'failed' OR b.db_dump = 'failed' OR b.volumes LIKE '%"status":"failed"%'
ORDER BY p.name;

-- name: SetVerifyAttempt :exec
-- Records when the backup that loaded and checked the project's dump began,
-- well or not. A project with no schedule has no row and needs none.
UPDATE backup_schedules SET verify_attempted_at = ? WHERE project_id = ?;

-- name: ListLatestVerifyProblems :many
-- Projects whose latest backup that tried to verify its dump found it
-- unverified, or could not run the check. A later check that passed, or
-- found no database, clears it. So does any later backup once the
-- project's schedule no longer checks, since no check would come to.
SELECT p.name AS project_name, b.id, b.kind, b.verify_status, b.verify_detail, b.finished_at
FROM projects p
JOIN backups b ON b.id = (
    SELECT l.id FROM backups l
    WHERE l.project_id = p.id AND l.status = 'done'
        AND l.verify_status IN ('verified', 'unverified', 'not_run', 'nothing')
    ORDER BY l.id DESC LIMIT 1
)
WHERE b.verify_status IN ('unverified', 'not_run')
    AND (
        b.id = (SELECT MAX(m.id) FROM backups m WHERE m.project_id = p.id AND m.status = 'done')
        OR EXISTS (
            SELECT 1 FROM backup_schedules s
            WHERE s.project_id = p.id AND s.enabled = 1 AND s.verify <> 'off'
        )
    )
ORDER BY p.name;
