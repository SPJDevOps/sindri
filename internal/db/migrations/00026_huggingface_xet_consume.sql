-- +goose Up
-- +goose StatementBegin

-- Hosted Hugging Face Xet upload, shard step (ADR 37). Additive: a binary from
-- before this migration never reads the column or the table.

-- A shard that names a xorb leases it while the server verifies and rebuilds the
-- file, so the commit that consumes xorbs cannot delete one a rebuild is
-- reading. One row per lease, so overlapping leases of one xorb (a retry, a
-- parallel shard) never shorten or release each other. A lease whose
-- leased_until has passed protects nothing. Taking a lease also lifts the xorb's
-- expires_at, which keeps the row a garbage-collection root; these rows root
-- nothing themselves and go with their xorb.
CREATE TABLE hf_staged_xorb_leases (
    repo_id      uuid        NOT NULL,
    actor        text        NOT NULL,
    xorb_hash    text        NOT NULL,
    lease_id     uuid        NOT NULL,
    leased_until timestamptz NOT NULL,
    PRIMARY KEY (repo_id, actor, xorb_hash, lease_id),
    FOREIGN KEY (repo_id, actor, xorb_hash)
        REFERENCES hf_staged_xorbs (repo_id, actor, xorb_hash) ON DELETE CASCADE
);

CREATE INDEX hf_staged_xorb_leases_until_idx ON hf_staged_xorb_leases (leased_until);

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
DROP TABLE IF EXISTS hf_staged_xorb_leases;

-- +goose StatementEnd
