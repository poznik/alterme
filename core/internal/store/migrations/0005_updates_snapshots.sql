-- Step 8: instance updates, rollback points, restore signal and encrypted snapshots. See docs/core-updates.md.

ALTER TABLE instances ADD COLUMN op TEXT NOT NULL DEFAULT '' CHECK (op IN ('', 'updating', 'rolling_back'));
ALTER TABLE instances ADD COLUMN pending_restored INTEGER NOT NULL DEFAULT 0 CHECK (pending_restored IN (0, 1));

CREATE TABLE instance_backups (
  id              TEXT PRIMARY KEY,
  instance        TEXT NOT NULL REFERENCES instances(name) ON DELETE CASCADE,
  module          TEXT NOT NULL,
  version         TEXT NOT NULL,
  manifest        BLOB NOT NULL,
  config          BLOB NOT NULL,
  secrets         BLOB NOT NULL,
  rights_sha256   TEXT NOT NULL,
  consented_at    INTEGER NOT NULL,
  service_spheres TEXT NOT NULL DEFAULT '[]',
  has_db          INTEGER NOT NULL CHECK (has_db IN (0, 1)),
  has_volume      INTEGER NOT NULL CHECK (has_volume IN (0, 1)),
  size_bytes      INTEGER NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL
);
CREATE INDEX instance_backups_inst_at ON instance_backups (instance, created_at DESC);

CREATE TABLE snapshot_settings (
  id           INTEGER PRIMARY KEY CHECK (id = 1),
  enabled      INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  hour_utc     INTEGER NOT NULL DEFAULT 3 CHECK (hour_utc BETWEEN 0 AND 23),
  keep         INTEGER NOT NULL DEFAULT 7 CHECK (keep BETWEEN 1 AND 30),
  last_auto_at INTEGER NOT NULL DEFAULT 0
);
INSERT INTO snapshot_settings (id) VALUES (1);

CREATE TABLE snapshots (
  id              TEXT PRIMARY KEY,
  filename        TEXT NOT NULL UNIQUE,
  kind            TEXT NOT NULL CHECK (kind IN ('manual', 'auto')),
  size_bytes      INTEGER NOT NULL,
  key_fingerprint TEXT NOT NULL,
  created_at      INTEGER NOT NULL
);
CREATE INDEX snapshots_at ON snapshots (created_at DESC);
