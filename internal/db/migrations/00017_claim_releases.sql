-- +goose Up
-- +goose StatementBegin

-- The audit record of a name or scope claim an operator released from a hosted
-- repository (SIN-56, ADR 24). A claim is a packages row that outlives its last
-- file, so releasing one deletes rows; this table is what remains of who did it
-- and why. name is what the operator asked to release: a package name or an
-- npm @scope. Additive: a binary one version back never names the table.
CREATE TABLE repository_claim_releases (
    id          bigserial   PRIMARY KEY,
    repo_id     uuid        NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    name        text        NOT NULL,
    released    text[]      NOT NULL DEFAULT '{}',
    released_by text        NOT NULL,
    reason      text        NOT NULL DEFAULT '',
    released_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX repository_claim_releases_repo_idx ON repository_claim_releases (repo_id, released_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS repository_claim_releases;

-- +goose StatementEnd
