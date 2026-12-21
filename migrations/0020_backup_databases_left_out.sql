-- Databases a backup's dump does not hold.
--
-- pg_dump writes one database. backups.databases_left_out holds the names of
-- the server's other databases when the dump was taken, one per line, so the
-- panel can say they are not backed up. Empty when there were none, when the
-- list could not be read, and for older backups.
--
-- Plain ADD COLUMN, as 0012 explains. An older binary ignores it.

ALTER TABLE backups ADD COLUMN databases_left_out TEXT NOT NULL DEFAULT '';
