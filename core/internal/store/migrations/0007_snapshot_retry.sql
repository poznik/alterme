ALTER TABLE snapshot_settings ADD COLUMN retry_auto_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE snapshot_settings ADD COLUMN last_auto_error TEXT NOT NULL DEFAULT '';

-- Previously last_auto_at recorded attempts, including failed ones.
UPDATE snapshot_settings SET last_auto_at = COALESCE(
    (SELECT MAX(created_at) FROM snapshots WHERE kind = 'auto'), 0
);
