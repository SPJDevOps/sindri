-- +goose Up
-- +goose StatementBegin

-- The repositories that placed the digest when the decision was recorded. Who
-- asked about a digest is shown only to a reader who can read every repository
-- that places it, now or then: placement can be removed later, and the log must
-- not hand a former co-tenant's callers to whoever is left. An empty array
-- means nothing placed it; NULL means unknown (rows written before this
-- column, or a lookup that failed), which readers treat as unreadable.
-- Additive and nullable: the binary one version back names its columns when it
-- copies rows in, so it keeps working.
ALTER TABLE admission_decisions ADD COLUMN placed_in uuid[];

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE admission_decisions DROP COLUMN IF EXISTS placed_in;

-- +goose StatementEnd
