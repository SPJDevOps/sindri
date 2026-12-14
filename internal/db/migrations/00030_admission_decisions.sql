-- +goose Up
-- +goose StatementBegin

-- Every answer GET /api/v1/decisions gave, appended asynchronously in batches
-- (ADR 40). Additive: a binary from before this migration never reads it. The
-- table is append-only and holds observation, not policy: the current answer
-- is always computed from lifecycle_current, never read back from here. The
-- caller's subject is recorded with each answer; cluster, namespace and
-- workload are present when the caller said where the question came from
-- (an admission webhook does, CI does not). The purge_uploads job removes
-- rows older than worker.retention.decisions.
CREATE TABLE admission_decisions (
    id          bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at          timestamptz NOT NULL,
    digest      text        NOT NULL,
    environment text        NOT NULL,
    decision    text        NOT NULL CHECK (decision IN ('approved', 'denied')),
    reason      text        NOT NULL,
    subject     text        NOT NULL,
    cluster     text,
    namespace   text,
    workload    text
);

CREATE INDEX admission_decisions_digest_idx ON admission_decisions (digest, at DESC);
CREATE INDEX admission_decisions_at_idx ON admission_decisions (at DESC);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS admission_decisions;

-- +goose StatementEnd
