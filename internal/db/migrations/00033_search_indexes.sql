-- +goose NO TRANSACTION
-- +goose Up
-- +goose StatementBegin

-- Global search (SIN-101) matches package names, tags, and versions by prefix
-- and substring with ILIKE. A btree index cannot answer a leading wildcard, so
-- the trigram extension gives these text columns a GIN index that can. The
-- extension is database-wide and additive; the index builds are concurrent so
-- a large table is not write-locked while they build. A concurrent build that
-- was interrupted leaves an invalid index behind, so drop that first.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- +goose StatementEnd
-- +goose StatementBegin

DROP INDEX CONCURRENTLY IF EXISTS packages_normalized_name_trgm_idx;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS packages_display_name_trgm_idx;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS tags_name_trgm_idx;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS versions_version_trgm_idx;

-- +goose StatementEnd
-- +goose StatementBegin

CREATE INDEX CONCURRENTLY packages_normalized_name_trgm_idx
    ON packages USING gin (normalized_name gin_trgm_ops);

-- +goose StatementEnd
-- +goose StatementBegin

CREATE INDEX CONCURRENTLY packages_display_name_trgm_idx
    ON packages USING gin (display_name gin_trgm_ops);

-- +goose StatementEnd
-- +goose StatementBegin

CREATE INDEX CONCURRENTLY tags_name_trgm_idx
    ON tags USING gin (name gin_trgm_ops);

-- +goose StatementEnd
-- +goose StatementBegin

CREATE INDEX CONCURRENTLY versions_version_trgm_idx
    ON versions USING gin (version gin_trgm_ops);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- The extension is left in place: it is shared with the database and harmless
-- without the indexes, while dropping it could fail on another object's use.
DROP INDEX CONCURRENTLY IF EXISTS versions_version_trgm_idx;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS tags_name_trgm_idx;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS packages_display_name_trgm_idx;
-- +goose StatementEnd
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS packages_normalized_name_trgm_idx;

-- +goose StatementEnd
