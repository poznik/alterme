-- Step 3: system components. NATS keys, component secrets, the incident log.

CREATE TABLE nats_users (
  name        TEXT PRIMARY KEY,             -- core, core-sys
  account     TEXT NOT NULL CHECK (account IN ('SYS', 'ALTERME')),
  public_key  TEXT NOT NULL UNIQUE,         -- U...
  seed        BLOB NOT NULL,                -- SU...
  created_at  INTEGER NOT NULL
);

CREATE TABLE component_secrets (
  name        TEXT PRIMARY KEY,             -- postgres.superuser
  value       BLOB NOT NULL,
  created_at  INTEGER NOT NULL
);

CREATE TABLE component_events (
  id          INTEGER PRIMARY KEY,
  at          INTEGER NOT NULL,             -- unix milliseconds
  component   TEXT NOT NULL,
  kind        TEXT NOT NULL,
  exit_code   INTEGER,
  message     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX component_events_at ON component_events (at);
