-- Gatekeeper schema: keys, spheres, members, places, instances cache and pass log.
-- Times are unix seconds.

CREATE TABLE gate_keys (
  kid          TEXT PRIMARY KEY,
  private_key  BLOB NOT NULL,
  created_at   INTEGER NOT NULL,
  retire_at    INTEGER
);

CREATE TABLE spheres (
  id          TEXT PRIMARY KEY,
  title       TEXT NOT NULL,
  created_at  INTEGER NOT NULL
);

CREATE TABLE members (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL,
  is_owner    INTEGER NOT NULL DEFAULT 0 CHECK (is_owner IN (0, 1)),
  acts        TEXT NOT NULL DEFAULT '[]',
  created_at  INTEGER NOT NULL
);

CREATE UNIQUE INDEX members_one_owner ON members (is_owner) WHERE is_owner = 1;

CREATE TABLE member_spheres (
  member  TEXT NOT NULL REFERENCES members (id) ON DELETE CASCADE,
  sphere  TEXT NOT NULL REFERENCES spheres (id),
  mode    TEXT NOT NULL CHECK (mode IN ('read', 'write')),
  PRIMARY KEY (member, sphere, mode)
);

CREATE TABLE member_accounts (
  member   TEXT NOT NULL REFERENCES members (id) ON DELETE CASCADE,
  channel  TEXT NOT NULL,
  account  TEXT NOT NULL,
  PRIMARY KEY (channel, account)
);

CREATE TABLE places (
  id         TEXT PRIMARY KEY,
  title      TEXT NOT NULL,
  channel    TEXT NOT NULL,
  address    TEXT NOT NULL,
  assistant  TEXT,
  created_at INTEGER NOT NULL,
  UNIQUE (channel, address)
);

CREATE TABLE place_spheres (
  place   TEXT NOT NULL REFERENCES places (id) ON DELETE CASCADE,
  sphere  TEXT NOT NULL REFERENCES spheres (id),
  PRIMARY KEY (place, sphere)
);

CREATE TABLE place_members (
  place   TEXT NOT NULL REFERENCES places (id) ON DELETE CASCADE,
  member  TEXT NOT NULL REFERENCES members (id) ON DELETE CASCADE,
  PRIMARY KEY (place, member)
);

CREATE TABLE service_spheres (
  instance  TEXT NOT NULL,
  sphere    TEXT NOT NULL REFERENCES spheres (id),
  PRIMARY KEY (instance, sphere)
);

CREATE TABLE instances_cache (
  name         TEXT PRIMARY KEY,
  data_access  TEXT NOT NULL CHECK (data_access IN ('none', 'pass', 'service')),
  data_owner   INTEGER NOT NULL DEFAULT 0 CHECK (data_owner IN (0, 1)),
  is_channel   INTEGER NOT NULL DEFAULT 0 CHECK (is_channel IN (0, 1)),
  acts         TEXT NOT NULL DEFAULT '[]',
  running      INTEGER NOT NULL DEFAULT 0 CHECK (running IN (0, 1)),
  updated_at   INTEGER NOT NULL
);

CREATE TABLE pass_log (
  id       INTEGER PRIMARY KEY,
  at       INTEGER NOT NULL,
  kind     TEXT NOT NULL CHECK (kind IN ('member', 'service', 'canary')),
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

CREATE INDEX pass_log_at ON pass_log (at);

INSERT INTO spheres (id, title, created_at) VALUES
  ('work', 'Работа', CAST(strftime('%s', 'now') AS INTEGER)),
  ('personal', 'Личное', CAST(strftime('%s', 'now') AS INTEGER)),
  ('family', 'Семья', CAST(strftime('%s', 'now') AS INTEGER));

INSERT INTO members (id, name, is_owner, acts, created_at) VALUES
  ('m_owner', 'Владелец', 1, '[]', CAST(strftime('%s', 'now') AS INTEGER));

INSERT INTO member_spheres (member, sphere, mode) VALUES
  ('m_owner', 'work', 'read'),
  ('m_owner', 'work', 'write'),
  ('m_owner', 'personal', 'read'),
  ('m_owner', 'personal', 'write'),
  ('m_owner', 'family', 'read'),
  ('m_owner', 'family', 'write');
