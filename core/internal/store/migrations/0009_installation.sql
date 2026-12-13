-- Decision 119: one IANA timezone for the whole installation. Empty means the
-- default: the core container's TZ when valid, otherwise UTC.
CREATE TABLE IF NOT EXISTS installation_settings (
  id       INTEGER PRIMARY KEY CHECK (id = 1),
  timezone TEXT NOT NULL DEFAULT ''
);
INSERT OR IGNORE INTO installation_settings (id) VALUES (1);
