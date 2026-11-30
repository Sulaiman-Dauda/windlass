-- Encrypted backups.
--
-- backups.encrypted_to holds the age public keys a backup's archive was
-- encrypted to, one per line, sorted; empty for a plain archive, which
-- every older backup is. A restore of an encrypted backup asks for a
-- matching secret key, which Windlass never stores. The keys new backups
-- use are the backups_encryption_recipients setting.

ALTER TABLE backups ADD COLUMN encrypted_to TEXT NOT NULL DEFAULT '';
