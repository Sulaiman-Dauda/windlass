-- Named volumes in backups.
--
-- backups.volumes is a JSON array of {"key", "name", "status", "reason",
-- "note", "size"}, one per top-level volume of the project's compose file:
-- status "included" when the archive holds it whole, "skipped" with why
-- when it was left out on purpose, "failed" with why when the copy broke.
-- Empty for backups taken before this migration, which held no volumes.
--
-- backup_schedules.skip_volumes is a JSON array of the volume keys a
-- project's backups leave out, manual backups included. Empty means none.
--
-- Plain ADD COLUMN, as 0012 explains. An older binary ignores both.

ALTER TABLE backups ADD COLUMN volumes TEXT NOT NULL DEFAULT '';
ALTER TABLE backup_schedules ADD COLUMN skip_volumes TEXT NOT NULL DEFAULT '';
