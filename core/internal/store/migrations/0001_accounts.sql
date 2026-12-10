-- Accounts, sessions, the one-time owner code and the snapshot public key.
-- Times are unix seconds.

CREATE TABLE accounts (
  id            INTEGER PRIMARY KEY,
  login         TEXT NOT NULL UNIQUE,
  role          TEXT NOT NULL CHECK (role IN ('owner', 'member')),
  password_hash TEXT NOT NULL,
  created_at    INTEGER NOT NULL,
  password_at   INTEGER NOT NULL
);

-- At most one owner, enforced by the schema rather than by code.
CREATE UNIQUE INDEX accounts_one_owner ON accounts (role) WHERE role = 'owner';

CREATE TABLE sessions (
  token_hash  BLOB PRIMARY KEY,
  account_id  INTEGER NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
  created_at  INTEGER NOT NULL,
  seen_at     INTEGER NOT NULL,
  user_agent  TEXT NOT NULL DEFAULT ''
);

CREATE INDEX sessions_account ON sessions (account_id);

CREATE TABLE setup_code (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  code_hash   BLOB NOT NULL,
  created_at  INTEGER NOT NULL
);

CREATE TABLE snapshot_key (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  public_key  BLOB NOT NULL,
  kdf         TEXT NOT NULL,
  created_at  INTEGER NOT NULL
);
