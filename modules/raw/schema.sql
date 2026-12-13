CREATE TABLE IF NOT EXISTS sources (
    id text PRIMARY KEY,
    collector text NOT NULL,
    key text NOT NULL,
    kind text NOT NULL,
    title text NOT NULL DEFAULT '',
    parent_id text REFERENCES sources,
    mode text NOT NULL DEFAULT 'pending' CHECK (mode IN ('pending', 'skip', 'read')),
    sphere text,
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    explicit boolean NOT NULL DEFAULT false,
    UNIQUE (collector, key),
    CHECK ((mode = 'read') = (sphere IS NOT NULL))
);
CREATE INDEX IF NOT EXISTS sources_parent ON sources(parent_id);

-- Each immutable version carries its original scope. Read access always joins sources.
CREATE TABLE IF NOT EXISTS records (
    seq bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    id text NOT NULL,
    version integer NOT NULL CHECK (version > 0),
    source_id text NOT NULL REFERENCES sources,
    external_id text NOT NULL,
    external_version text NOT NULL,
    at timestamptz NOT NULL,
    body jsonb NOT NULL,
    attachments jsonb NOT NULL,
    content_hash text NOT NULL,
    revision bigint NOT NULL,
    sphere text NOT NULL,
    search_vector tsvector GENERATED ALWAYS AS (
        to_tsvector('russian', coalesce(body->>'subject', '') || ' ' || (body->>'text'))
    ) STORED,
    PRIMARY KEY (id, version),
    UNIQUE (source_id, external_id, external_version)
);
ALTER TABLE records ADD COLUMN IF NOT EXISTS deleted boolean NOT NULL DEFAULT false;
ALTER TABLE records ADD COLUMN IF NOT EXISTS kind text NOT NULL DEFAULT 'message'
    CHECK (kind IN ('message', 'event'));
CREATE INDEX IF NOT EXISTS records_search ON records USING gin(search_vector);
CREATE INDEX IF NOT EXISTS records_thread ON records(source_id, (body->>'thread'), at);

CREATE TABLE IF NOT EXISTS receipts (
    collector text NOT NULL,
    event_id text NOT NULL,
    result jsonb NOT NULL,
    PRIMARY KEY (collector, event_id)
);

CREATE TABLE IF NOT EXISTS outbox (
    event_id text PRIMARY KEY,
    event_type text NOT NULL,
    body jsonb NOT NULL,
    sphere text
);
