-- Decision 125: the delivery flag for routes.list and the press pass kind.
ALTER TABLE instances_cache ADD COLUMN is_delivery INTEGER NOT NULL DEFAULT 0 CHECK (is_delivery IN (0, 1));

CREATE TABLE pass_log_new (
  id       INTEGER PRIMARY KEY,
  at       INTEGER NOT NULL,
  kind     TEXT NOT NULL CHECK (kind IN ('member', 'service', 'canary', 'press')),
  source   TEXT NOT NULL,
  member   TEXT NOT NULL DEFAULT '',
  place    TEXT NOT NULL DEFAULT '',
  result   TEXT NOT NULL CHECK (result IN ('issued', 'denied')),
  reason   TEXT NOT NULL DEFAULT '',
  jti      TEXT NOT NULL DEFAULT '',
  read     TEXT NOT NULL DEFAULT '',
  write    TEXT NOT NULL DEFAULT '',
  acts     TEXT NOT NULL DEFAULT ''
);
INSERT INTO pass_log_new SELECT id, at, kind, source, member, place, result, reason, jti, read, write, acts FROM pass_log;
DROP TABLE pass_log;
ALTER TABLE pass_log_new RENAME TO pass_log;
CREATE INDEX pass_log_at ON pass_log (at);
