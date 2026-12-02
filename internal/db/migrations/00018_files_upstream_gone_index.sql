-- +goose NO TRANSACTION
-- +goose Up
-- +goose StatementBegin

-- Retention's DeleteGoneProxyFiles looks for files flagged longer than the stale
-- allowance ago, ordered by the flag (SIN-54, SIN-65). Almost every file is
-- unflagged, so the index holds only the flagged rows: it stays tiny, and
-- upstream_gone_at < x implies the predicate, so the planner can use it.
-- Additive: a binary one version back neither names nor needs the index.
-- Concurrently, so a large files table is not write-locked while it builds; that
-- needs a migration outside a transaction (goose's session lock still serialises it).
CREATE INDEX CONCURRENTLY IF NOT EXISTS files_upstream_gone_at_idx ON files (upstream_gone_at)
    WHERE upstream_gone_at IS NOT NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX CONCURRENTLY IF EXISTS files_upstream_gone_at_idx;

-- +goose StatementEnd
