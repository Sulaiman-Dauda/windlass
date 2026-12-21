-- API tokens that never expire.
--
-- A flag rather than a nullable expires_at: SQLite cannot drop a NOT NULL
-- without rebuilding the table, and 0011 says why a rebuild would erase
-- audit_log.token_id. A flagged row stores an empty expires_at, so no reader
-- can mistake a made-up far-off date for a real one. An older binary cannot
-- parse the empty value and refuses the token, which fails safe.

ALTER TABLE api_tokens ADD COLUMN never_expires INTEGER NOT NULL DEFAULT 0
    CHECK (never_expires IN (0, 1) AND (never_expires = 0 OR expires_at = ''));
