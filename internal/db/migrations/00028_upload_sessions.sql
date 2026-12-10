-- +goose Up
-- +goose StatementBegin

-- Chunked upload sessions shared by every replica (ADR 39). Additive: a binary
-- from before this migration never reads the table, and keeps its sessions in
-- process memory as it did.
--
-- hash_state is the running SHA-256 of the bytes staged so far, so that the
-- replica that commits needs no pass over them. backend_state is the storage
-- backend's own opaque state (S3 part ETags, the tail object). Both are
-- written only by the server and only under the lease.
--
-- A request owns a session while lease_token is set and lease_expires_at is in
-- the future. Saving clears the lease, and is fenced by the token, so a request
-- that lost its lease cannot overwrite the replica that took over.
CREATE TABLE upload_sessions (
    id               text        PRIMARY KEY,
    repo_id          uuid        NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    actor            text        NOT NULL,
    size             bigint      NOT NULL DEFAULT 0 CHECK (size >= 0),
    hash_state       bytea       NOT NULL,
    backend_state    bytea       NOT NULL,
    lease_token      uuid,
    lease_expires_at timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    last_active_at   timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX upload_sessions_last_active_idx ON upload_sessions (last_active_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS upload_sessions;

-- +goose StatementEnd
