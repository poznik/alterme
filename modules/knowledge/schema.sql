-- Knowledge: topic tree, people, items with their raw sources, and the edit log.
-- Access is by spheres; release also needs current raw revisions (decision 131).

CREATE TABLE IF NOT EXISTS nodes (
    id text PRIMARY KEY,
    parent text REFERENCES nodes,
    kind text NOT NULL CHECK (kind IN ('sphere', 'area', 'topic', 'series', 'instance', 'other')),
    title text NOT NULL,
    aliases text[] NOT NULL DEFAULT '{}',
    sphere text NOT NULL,
    status text NOT NULL DEFAULT 'active'
        CHECK (status IN ('candidate', 'active', 'closed', 'archived')),
    start_at timestamptz,
    end_at timestamptz,
    evidence jsonb NOT NULL DEFAULT '{}',
    human_fields text[] NOT NULL DEFAULT '{}',
    updated_at timestamptz NOT NULL DEFAULT now(),
    CHECK ((kind = 'sphere') = (parent IS NULL))
);
CREATE UNIQUE INDEX IF NOT EXISTS nodes_sphere_root ON nodes (sphere) WHERE kind = 'sphere';
CREATE UNIQUE INDEX IF NOT EXISTS nodes_sphere_other ON nodes (sphere) WHERE kind = 'other';
CREATE INDEX IF NOT EXISTS nodes_parent ON nodes (parent);

CREATE TABLE IF NOT EXISTS people (
    id text PRIMARY KEY,
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Spheres live on facts, not on the card: a card shows only facts of the pass spheres.
CREATE TABLE IF NOT EXISTS person_facts (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    person text NOT NULL REFERENCES people,
    kind text NOT NULL
        CHECK (kind IN ('name', 'address', 'org', 'role', 'relation', 'participation')),
    value jsonb NOT NULL,
    sphere text NOT NULL,
    sources jsonb NOT NULL DEFAULT '[]',
    UNIQUE (person, kind, value, sphere)
);
CREATE INDEX IF NOT EXISTS person_facts_person ON person_facts (person);
CREATE INDEX IF NOT EXISTS person_facts_address ON person_facts ((value #>> '{}'))
    WHERE kind = 'address';

CREATE TABLE IF NOT EXISTS items (
    seq bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    id text PRIMARY KEY,
    kind text NOT NULL CHECK (kind IN ('news', 'task', 'commitment', 'note', 'event',
        'decision', 'question', 'list-item', 'document', 'agenda')),
    text text NOT NULL,
    details text NOT NULL DEFAULT '',
    node text NOT NULL REFERENCES nodes,
    people text[] NOT NULL DEFAULT '{}',
    owner text,
    due timestamptz,
    status text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'done', 'archived')),
    importance smallint CHECK (importance BETWEEN 0 AND 10),
    sources jsonb NOT NULL DEFAULT '[]',
    spheres text[] NOT NULL CHECK (cardinality(spheres) > 0),
    produced_by text,
    key text,
    merged_into text REFERENCES items,
    human_fields text[] NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (produced_by, key)
);
CREATE INDEX IF NOT EXISTS items_node ON items (node);
CREATE INDEX IF NOT EXISTS items_due ON items (due) WHERE status = 'open';
CREATE INDEX IF NOT EXISTS items_sources ON items USING gin (sources jsonb_path_ops);

CREATE TABLE IF NOT EXISTS edits (
    seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at timestamptz NOT NULL DEFAULT now(),
    entity text NOT NULL CHECK (entity IN ('node', 'person', 'item', 'proposal')),
    entity_id text NOT NULL,
    actor_kind text NOT NULL CHECK (actor_kind IN ('member', 'instance')),
    actor text NOT NULL,
    field text NOT NULL,
    before jsonb,
    after jsonb
);
CREATE INDEX IF NOT EXISTS edits_entity ON edits (entity, entity_id, seq);

-- One-time button tokens: only the hash is stored, the result answers repeats.
CREATE TABLE IF NOT EXISTS offers (
    token_hash text PRIMARY KEY,
    item text NOT NULL REFERENCES items,
    action text NOT NULL CHECK (action IN ('done')),
    members text[] NOT NULL CHECK (cardinality(members) > 0),
    expires timestamptz NOT NULL,
    created_by text NOT NULL,
    used_by text,
    used_at timestamptz,
    result jsonb
);

CREATE TABLE IF NOT EXISTS proposals (
    id text PRIMARY KEY,
    op text NOT NULL CHECK (op IN ('merge', 'create-node')),
    targets text[] NOT NULL DEFAULT '{}',
    payload jsonb NOT NULL,
    reason text NOT NULL,
    evidence jsonb NOT NULL DEFAULT '[]',
    spheres text[] NOT NULL CHECK (cardinality(spheres) > 0),
    fingerprint text NOT NULL UNIQUE,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'accepted', 'rejected')),
    created_by text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    decided_by text,
    decided_at timestamptz
);

CREATE TABLE IF NOT EXISTS outbox (
    event_id text PRIMARY KEY,
    event_type text NOT NULL,
    body jsonb NOT NULL,
    spheres text[] NOT NULL
);
