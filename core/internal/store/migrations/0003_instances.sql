-- Step 5: the catalog index and module instances. See docs/core-instances.md.

CREATE TABLE catalog_index (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  source      TEXT NOT NULL,
  body        BLOB NOT NULL,
  sha256      TEXT NOT NULL,
  fetched_at  INTEGER NOT NULL,
  error       TEXT NOT NULL DEFAULT ''     -- the last failed load
);

CREATE TABLE instances (
  name          TEXT PRIMARY KEY,
  module        TEXT NOT NULL,
  version       TEXT NOT NULL,
  manifest      BLOB NOT NULL,               -- JSON from the index, image with digest
  phase         TEXT NOT NULL CHECK (phase IN ('installing', 'ready', 'removing')),
  desired       TEXT NOT NULL CHECK (desired IN ('running', 'stopped')),
  config        BLOB NOT NULL,
  rights_sha256 TEXT NOT NULL,               -- what the operator agreed to
  consented_at  INTEGER NOT NULL,
  db_password   BLOB,
  created_at    INTEGER NOT NULL
);

CREATE TABLE instance_secrets (
  instance    TEXT NOT NULL REFERENCES instances(name) ON DELETE CASCADE,
  key         TEXT NOT NULL,
  value       BLOB NOT NULL,
  updated_at  INTEGER NOT NULL,
  PRIMARY KEY (instance, key)
);
