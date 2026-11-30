-- What a backup left out of its archive.
--
-- backups.skipped_paths is a JSON array of {"path", "kind", "reason"}, the project
-- paths the archive does not hold: a database's bind-mounted files when its
-- dump is in the archive, or files Windlass could not read and Docker could
-- not copy. A restore keeps those paths from the project as it is. Empty
-- for a backup that left nothing out, and for backups taken before this
-- migration, which failed outright on a file they could not read.
--
-- Plain ADD COLUMN, as 0012 explains. An older binary ignores the column.

ALTER TABLE backups ADD COLUMN skipped_paths TEXT NOT NULL DEFAULT '';
