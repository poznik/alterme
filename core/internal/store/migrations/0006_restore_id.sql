ALTER TABLE instances ADD COLUMN restore_id TEXT NOT NULL DEFAULT '';
ALTER TABLE instance_backups ADD COLUMN pending_restored INTEGER NOT NULL DEFAULT 0 CHECK (pending_restored IN (0, 1));

UPDATE instances SET restore_id = lower(hex(randomblob(16))) WHERE pending_restored = 1;
