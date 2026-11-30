-- Verified backups and archive hashes.
--
-- backups.verify_status says whether the backup's database dump was loaded
-- into a throwaway copy of the database and counted: "verified", or
-- "unverified" when the load or the check failed, "not_run" when it was
-- asked for but could not run (too little memory, the copy did not start),
-- "nothing" when there was no dump to load or no way to check one, and
-- empty when it was not asked for. verify_detail holds the counts or the
-- reason; verify_tables and verify_rows the counts of a verified dump.
--
-- backups.sha256 is the hex SHA-256 of the archive file as written. A
-- restore refuses an archive whose hash differs. Empty for older backups.
--
-- backup_schedules.verify is off, weekly or every: how often a project's
-- scheduled backups verify the dump. verify_attempted_at is when the
-- backup whose dump was last loaded and checked began, kept here rather
-- than read from backups so retention cannot delete it. Empty until then.
--
-- Plain ADD COLUMN, as 0012 explains. An older binary ignores them.

ALTER TABLE backups ADD COLUMN verify_status TEXT NOT NULL DEFAULT '';
ALTER TABLE backups ADD COLUMN verify_detail TEXT NOT NULL DEFAULT '';
ALTER TABLE backups ADD COLUMN verify_tables INTEGER;
ALTER TABLE backups ADD COLUMN verify_rows INTEGER;
ALTER TABLE backups ADD COLUMN sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE backup_schedules ADD COLUMN verify TEXT NOT NULL DEFAULT 'off';
ALTER TABLE backup_schedules ADD COLUMN verify_attempted_at TEXT NOT NULL DEFAULT '';
