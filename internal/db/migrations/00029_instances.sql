-- +goose Up
-- +goose StatementBegin

-- One row per running serve process (ADR 20, ADR 39). Additive: a binary from
-- before this migration never reads it. Each process upserts its row every few
-- seconds, so last_seen_at says whether it is alive, and config_hash lets an
-- operator spot replicas running different configurations. stopped_at is set on
-- a clean stop. The purge_uploads job removes rows not seen for a week.
CREATE TABLE instances (
    id           text        PRIMARY KEY,
    host         text        NOT NULL,
    mode         text        NOT NULL CHECK (mode IN ('both', 'api', 'worker')),
    version      text        NOT NULL,
    config_hash  text        NOT NULL,
    started_at   timestamptz NOT NULL,
    last_seen_at timestamptz NOT NULL,
    stopped_at   timestamptz
);

CREATE INDEX instances_last_seen_idx ON instances (last_seen_at);


-- The key that makes config_hash a keyed hash (HMAC-SHA256), so a hash shown to
-- an operator cannot be used to test guesses at a weak secret offline. One row
-- per deployment; the first process to start inserts it, and every replica then
-- reads the same value.
CREATE TABLE fingerprint_key (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    key       bytea   NOT NULL CHECK (octet_length(key) = 32)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS fingerprint_key;
DROP TABLE IF EXISTS instances;

-- +goose StatementEnd
