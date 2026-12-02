-- +goose Up
-- +goose StatementBegin

-- The repository a Sindri-produced piece of evidence was verified in (ADR 36).
-- A signature's evidence names the signer and carries the bundle, which is the
-- same information the referrers API shows only to readers of the repository
-- the bundle was pushed to (invariant I2), so the evidence is read only by
-- callers who can read this one. NULL means subject-wide, which is what every
-- row written before this column, and every document a client attaches, is.
-- Additive and nullable: a binary one version back neither names nor needs it.
-- Rows go with the repository, because the verification was of its placement.
ALTER TABLE evidence
    ADD COLUMN repo_id uuid REFERENCES repositories (id) ON DELETE CASCADE;

CREATE INDEX evidence_repo_idx ON evidence (repo_id) WHERE repo_id IS NOT NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP INDEX IF EXISTS evidence_repo_idx;
ALTER TABLE evidence DROP COLUMN IF EXISTS repo_id;

-- +goose StatementEnd
