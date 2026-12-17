-- +goose NO TRANSACTION
-- +goose Up
-- +goose StatementBegin

-- The commit history of one repository id is a walk down hf_ref_events from newest
-- to oldest (SIN-143). The table had no index but its key. The package is indexed
-- in lower case because an id ignores ASCII case and each event keeps the spelling
-- its writer used.
-- Additive: a binary one version back neither names nor needs the index.
-- Concurrently, so a large table is not write-locked while it builds. A concurrent
-- build that was interrupted leaves an invalid index behind, so drop that first.
DROP INDEX CONCURRENTLY IF EXISTS hf_ref_events_package_idx;

-- +goose StatementEnd
-- +goose StatementBegin

CREATE INDEX CONCURRENTLY hf_ref_events_package_idx
    ON hf_ref_events (repository, lower(package COLLATE "C"), id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX CONCURRENTLY IF EXISTS hf_ref_events_package_idx;

-- +goose StatementEnd
