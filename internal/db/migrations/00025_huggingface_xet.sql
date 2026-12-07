-- +goose Up
-- +goose StatementBegin

-- Hosted Hugging Face Xet upload (ADR 37). Additive: a binary from before this
-- migration never reads the table.

-- One xorb uploaded through the Xet CAS routes, stored as a sha256 blob of its
-- raw serialized bytes and keyed by the staging scope (repository and actor)
-- and the xorb's Xet hash, so a commit on any replica finds it. The size,
-- chunk count and compact chunk index are what the validated upload yielded, so
-- the commit need not parse the bytes again. Unexpired rows are a GC root; the
-- commit that consumes them deletes them, and the garbage collector reclaims
-- the blobs.
CREATE TABLE hf_staged_xorbs (
    repo_id           uuid        NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    actor             text        NOT NULL,
    xorb_hash         text        NOT NULL,
    blob_digest       text        NOT NULL REFERENCES blobs (digest),
    size              bigint      NOT NULL CHECK (size > 0),
    uncompressed_size bigint      NOT NULL CHECK (uncompressed_size > 0),
    chunk_count       integer     NOT NULL CHECK (chunk_count > 0),
    chunk_index       bytea       NOT NULL,
    expires_at        timestamptz NOT NULL,
    PRIMARY KEY (repo_id, actor, xorb_hash)
);

CREATE INDEX hf_staged_xorbs_blob_idx ON hf_staged_xorbs (blob_digest);
CREATE INDEX hf_staged_xorbs_expires_idx ON hf_staged_xorbs (expires_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS hf_staged_xorbs;

-- +goose StatementEnd
