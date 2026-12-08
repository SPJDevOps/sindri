-- +goose Up
-- +goose StatementBegin

-- Hosted Hugging Face Xet upload, dedup across uploads (ADR 37). Additive: a
-- binary from before this migration never reads these tables.

-- Where each term of a rebuilt staged file landed in that file: the xorb it
-- came from, the chunk range it took, and the file offset of its first byte.
-- The rows go with the staged blob (cascade) and root nothing; the commit that
-- places the blob promotes them to hf_xorb_ranges.
CREATE TABLE hf_staged_blob_ranges (
    repo_id     uuid   NOT NULL,
    actor       text   NOT NULL,
    blob_digest text   NOT NULL,
    xorb_hash   text   NOT NULL,
    chunk_start integer NOT NULL CHECK (chunk_start >= 0),
    chunk_end   integer NOT NULL CHECK (chunk_end > chunk_start),
    file_offset bigint NOT NULL CHECK (file_offset >= 0),
    PRIMARY KEY (repo_id, actor, blob_digest, xorb_hash, chunk_start, chunk_end, file_offset),
    FOREIGN KEY (repo_id, blob_digest, actor)
        REFERENCES hf_staged_blobs (repo_id, blob_digest, actor) ON DELETE CASCADE
);

-- The chunk list of a xorb a commit consumed, kept after the xorb's bytes are
-- deleted. It is the staged row's chunk_index as it was, so the adapter decodes
-- it as it decodes a staged one. Scoped to the repository: a xorb hash is
-- content, and the same hash in another repository is another row. It holds no
-- blob reference and roots nothing; the purge removes rows no range uses.
CREATE TABLE hf_xorb_chunks (
    repo_id     uuid        NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    xorb_hash   text        NOT NULL,
    chunk_count integer     NOT NULL CHECK (chunk_count > 0),
    chunk_index bytea       NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_id, xorb_hash)
);

-- Where a consumed xorb's chunks now sit inside a file placed in the
-- repository, so a later shard that names the xorb can be rebuilt from that
-- file. A range is usable only while the blob is still placed in this
-- repository (hf_placed_blobs below), which the lookup checks every time (I2). The
-- reference to blobs makes the garbage collector delete a collected blob's
-- ranges before the blob row; a blob it collects is unplaced, so they are dead.
CREATE TABLE hf_xorb_ranges (
    repo_id     uuid    NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    xorb_hash   text    NOT NULL,
    chunk_start integer NOT NULL,
    chunk_end   integer NOT NULL,
    blob_digest text    NOT NULL REFERENCES blobs (digest),
    file_offset bigint  NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_id, xorb_hash, chunk_start, chunk_end, blob_digest, file_offset)
);

CREATE INDEX hf_xorb_ranges_blob_idx ON hf_xorb_ranges (blob_digest);

-- The blobs placed in each repository, for the knowledge queries: a
-- repository_blobs row, or a files row that is not gone upstream. A hosted
-- Hugging Face commit places through files, so repository_blobs alone would
-- miss every committed file. It mirrors the files and repository_blobs
-- branches of ListPlacingRepositories (artifact.sql), the predicate of
-- CheckPlacement (I2); the other branches (tags, manifests) place manifests,
-- which a range never names.
CREATE VIEW hf_placed_blobs AS
SELECT rb.repo_id, rb.digest FROM repository_blobs rb
UNION
SELECT p.repo_id, f.blob_digest AS digest
FROM files f
JOIN versions v ON v.id = f.version_id
JOIN packages p ON p.id = v.package_id
WHERE f.upstream_gone_at IS NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP VIEW IF EXISTS hf_placed_blobs;
DROP TABLE IF EXISTS hf_xorb_ranges;
DROP TABLE IF EXISTS hf_xorb_chunks;
DROP TABLE IF EXISTS hf_staged_blob_ranges;

-- +goose StatementEnd
