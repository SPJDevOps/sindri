-- +goose Up
-- +goose StatementBegin

-- Hosted Hugging Face Xet upload, shard step (ADR 37). Additive: a binary from
-- before this migration never reads the column or the table.

-- A shard that names a xorb leases it while the server verifies and rebuilds the
-- file, so nothing the rebuild reads can expire or be consumed under it. NULL, or
-- a time in the past, means no lease. A lease also lifts expires_at, so the row
-- stays a garbage-collection root for as long as it is leased.
ALTER TABLE hf_staged_xorbs ADD COLUMN leased_until timestamptz;

-- Which xorbs a rebuilt staged file was assembled from. The commit that places
-- the file consumes its xorbs, and this table says which ones no other staged
-- file still needs. It holds no blob reference of its own, so it roots nothing:
-- the xorb rows and the staged blob rows do. Dropping a staged blob, whether
-- consumed or expired, drops its links.
CREATE TABLE hf_staged_blob_xorbs (
    repo_id     uuid NOT NULL,
    actor       text NOT NULL,
    blob_digest text NOT NULL,
    xorb_hash   text NOT NULL,
    PRIMARY KEY (repo_id, actor, blob_digest, xorb_hash),
    FOREIGN KEY (repo_id, blob_digest, actor)
        REFERENCES hf_staged_blobs (repo_id, blob_digest, actor) ON DELETE CASCADE
);

CREATE INDEX hf_staged_blob_xorbs_xorb_idx ON hf_staged_blob_xorbs (repo_id, actor, xorb_hash);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS hf_staged_blob_xorbs;
ALTER TABLE hf_staged_xorbs DROP COLUMN IF EXISTS leased_until;

-- +goose StatementEnd
