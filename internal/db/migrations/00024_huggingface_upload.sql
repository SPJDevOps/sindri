-- +goose Up
-- +goose StatementBegin

-- Hosted Hugging Face upload (ADR 37, decisions 7 and 9). Additive: a binary
-- from before this migration never reads either table.

-- The keys that sign upload URLs, shared by every replica without a setting.
-- The newest key (highest seq) signs; verification accepts every row that is
-- left. A key is deleted only once a newer key has been current for longer
-- than the longest URL lifetime, so a URL signed with it has expired by then.
-- The secret signs only URLs that stage bytes the holder already had: it
-- reads nothing and places nothing (ADR 37 decision 7).
CREATE TABLE hf_signing_keys (
    seq        bigserial   PRIMARY KEY,
    id         text        NOT NULL UNIQUE,
    secret     bytea       NOT NULL CHECK (octet_length(secret) >= 32),
    created_at timestamptz NOT NULL DEFAULT now()
);

-- One part of a multipart upload, stored as its own blob and keyed by the
-- staging scope (repository and actor), the target oid and the part number, so
-- a completion on any replica finds it. Unexpired rows are a GC root; the
-- completion deletes them, and the garbage collector reclaims the blobs.
CREATE TABLE hf_staged_parts (
    repo_id     uuid        NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    actor       text        NOT NULL,
    oid         text        NOT NULL,
    part_number integer     NOT NULL CHECK (part_number > 0),
    blob_digest text        NOT NULL REFERENCES blobs (digest),
    size        bigint      NOT NULL CHECK (size >= 0),
    expires_at  timestamptz NOT NULL,
    PRIMARY KEY (repo_id, actor, oid, part_number)
);
-- Who removed a repository id, and how many commits went with it. Append only by
-- convention, no foreign keys: it outlives the package.
CREATE TABLE hf_repo_deletions (
    id         bigserial   PRIMARY KEY,
    repository text        NOT NULL,
    package    text        NOT NULL,
    commits    integer     NOT NULL,
    deleted_by text        NOT NULL,
    deleted_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX hf_staged_parts_blob_idx ON hf_staged_parts (blob_digest);
CREATE INDEX hf_staged_parts_expires_idx ON hf_staged_parts (expires_at);
CREATE INDEX hf_staged_blobs_expires_idx ON hf_staged_blobs (expires_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS hf_staged_blobs_expires_idx;
DROP TABLE IF EXISTS hf_repo_deletions;
DROP TABLE IF EXISTS hf_staged_parts;
DROP TABLE IF EXISTS hf_signing_keys;

-- +goose StatementEnd
