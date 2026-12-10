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

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS instances;

-- +goose StatementEnd
