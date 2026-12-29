-- 0001_core: runs, durable work units, checkpoints, locks, raw payload layer, coverage.
-- Migrations are forward-only and non-destructive; each file runs once inside a transaction.

CREATE TABLE sync_run (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    mode          text        NOT NULL CHECK (mode IN ('backfill','sync','repair','discover','probe')),
    status        text        NOT NULL CHECK (status IN ('RUNNING','COMPLETED','PARTIAL','FAILED','CANCELLED')),
    cutoff        timestamptz NOT NULL,              -- fixed UTC upper bound, persisted and reused on resume
    window_from   timestamptz,                       -- explicit repair window (never advances checkpoints)
    window_to     timestamptz,
    sources       text[]      NOT NULL DEFAULT '{}', -- empty = all sources
    reconcile     boolean     NOT NULL DEFAULT false,
    config_hash   text        NOT NULL,
    owner         text        NOT NULL,
    started_at    timestamptz NOT NULL DEFAULT now(),
    heartbeat_at  timestamptz NOT NULL DEFAULT now(),
    finished_at   timestamptz,
    error         text,
    params        jsonb       NOT NULL DEFAULT '{}'
);
CREATE INDEX sync_run_status_idx ON sync_run (status, mode);

-- A work unit is the smallest durable, retryable piece of collection.
-- chain:   units of one chain run strictly in stage order (e.g. one repository);
-- barrier: unit waits until every lower-stage unit of the run is terminal.
CREATE TABLE work_unit (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id           bigint      NOT NULL REFERENCES sync_run (id) ON DELETE CASCADE,
    stage            text        NOT NULL,
    stage_order      int         NOT NULL,
    kind             text        NOT NULL,
    source           text        NOT NULL,
    chain            text        NOT NULL,
    barrier          boolean     NOT NULL DEFAULT false,
    scope_key        text        NOT NULL,
    params           jsonb       NOT NULL DEFAULT '{}',
    status           text        NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING','RUNNING','COMPLETED','FAILED')),
    attempts         int         NOT NULL DEFAULT 0,
    max_attempts     int         NOT NULL DEFAULT 5,
    retry_at         timestamptz,
    lease_owner      text,
    lease_token      bigint      NOT NULL DEFAULT 0,  -- fencing token, bumped on every claim
    lease_expires_at timestamptz,
    heartbeat_at     timestamptz,
    progress         jsonb       NOT NULL DEFAULT '{}',
    error            text,                            -- sanitised
    created_at       timestamptz NOT NULL DEFAULT now(),
    started_at       timestamptz,
    completed_at     timestamptz,
    UNIQUE (run_id, kind, scope_key)
);
CREATE INDEX work_unit_claim_idx ON work_unit (run_id, status, stage_order, id);
CREATE INDEX work_unit_chain_idx ON work_unit (run_id, chain, stage_order);

-- Incremental high-water marks. A row exists only for a scope whose inception backfill completed;
-- high_water is always a successful run cutoff (never an attempt time or a max observed timestamp).
CREATE TABLE checkpoint (
    source          text        NOT NULL,
    scope_key       text        NOT NULL,
    stream          text        NOT NULL,
    high_water      timestamptz NOT NULL,
    backfill_cutoff timestamptz NOT NULL,
    backfill_run_id bigint,
    last_run_id     bigint,
    last_reconciled_at timestamptz,
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (source, scope_key, stream)
);

-- Run-level exclusivity per source with a fencing token.
CREATE SEQUENCE scope_lock_token_seq;
CREATE TABLE scope_lock (
    scope_key   text        PRIMARY KEY,
    owner       text        NOT NULL,
    token       bigint      NOT NULL,
    run_id      bigint,
    acquired_at timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL
);

-- Layer 1: sanitised raw observations. Each distinct content is kept (history); identical content
-- only bumps the observation counters.
CREATE TABLE raw_payload (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source           text        NOT NULL,
    entity_kind      text        NOT NULL,
    entity_key       text        NOT NULL,
    endpoint         text        NOT NULL,
    schema_version   int         NOT NULL,
    content_hash     text        NOT NULL,
    payload          jsonb       NOT NULL,
    first_observed_at timestamptz NOT NULL,
    last_observed_at  timestamptz NOT NULL,
    observations     int         NOT NULL DEFAULT 1,
    first_run_id     bigint,
    last_run_id      bigint,
    UNIQUE (source, entity_kind, entity_key, content_hash)
);
CREATE INDEX raw_payload_entity_idx ON raw_payload (source, entity_kind, entity_key, last_observed_at DESC);

-- Per source/scope/stream freshness and completeness, published for the dashboard.
CREATE TABLE coverage (
    source          text        NOT NULL,
    scope_key       text        NOT NULL,
    stream          text        NOT NULL,
    label           text        NOT NULL DEFAULT '',
    status          text        NOT NULL CHECK (status IN ('OK','PARTIAL','FAILED','INACCESSIBLE','DELETED','EMPTY','UNAVAILABLE','PENDING')),
    detail          text        NOT NULL DEFAULT '',
    data_through    timestamptz,
    last_success_at timestamptz,
    last_attempt_at timestamptz,
    sample_size     bigint,
    gaps            bigint      NOT NULL DEFAULT 0,
    run_id          bigint,
    PRIMARY KEY (source, scope_key, stream)
);

-- Discovery snapshots (repositories, JIRA projects): what was visible when.
CREATE TABLE discovery_snapshot (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source     text        NOT NULL,
    scope      text        NOT NULL,
    taken_at   timestamptz NOT NULL,
    run_id     bigint,
    complete   boolean     NOT NULL,
    item_count int         NOT NULL,
    items      jsonb       NOT NULL  -- [{id, name, state}]
);
CREATE INDEX discovery_snapshot_idx ON discovery_snapshot (source, scope, taken_at DESC);

-- Operator actions that change interpretation (branch overrides, status approvals, mappings).
CREATE TABLE audit_log (
    id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at      timestamptz NOT NULL DEFAULT now(),
    actor   text        NOT NULL,
    action  text        NOT NULL,
    subject text        NOT NULL,
    detail  jsonb       NOT NULL DEFAULT '{}'
);
