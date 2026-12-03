-- +goose Up
-- +goose StatementBegin

-- Hugging Face as the fourth protocol (ADR 37). The protocol and subject-kind
-- lists gain an entry; a commit is a version whose canonical manifest is a
-- blob the garbage collector must keep; refs are mutable pointers with an
-- append-only history, modelled on dist_tags (migration 00008).

ALTER TABLE repositories DROP CONSTRAINT repositories_protocol_check;
ALTER TABLE repositories ADD CONSTRAINT repositories_protocol_check
    CHECK (protocol IN ('oci', 'pypi', 'npm', 'huggingface'));

ALTER TABLE subjects DROP CONSTRAINT subjects_kind_check;
ALTER TABLE subjects ADD CONSTRAINT subjects_kind_check
    CHECK (kind IN ('oci-manifest', 'oci-index', 'pypi-dist', 'file', 'npm-tarball', 'hf-commit'));

-- The digest of a hosted commit's manifest. NULL for every other version. The
-- GC root query reads it, because an unpromoted commit has no ledger history
-- to keep its manifest alive. The manifest is a pure function of the commit's
-- files rows, so a missing one is rebuilt byte for byte.
ALTER TABLE versions ADD COLUMN manifest_digest text REFERENCES blobs (digest);
CREATE INDEX versions_manifest_digest_idx ON versions (manifest_digest)
    WHERE manifest_digest IS NOT NULL;

-- A Hugging Face proxy refuses a gated or private upstream repository unless the
-- operator opted in for this repository (ADR 37 decision 8).
ALTER TABLE remotes ADD COLUMN allow_gated boolean NOT NULL DEFAULT false;

-- Branches and tags: mutable pointers from a name to a commit, per package.
CREATE TABLE hf_refs (
    package_id uuid NOT NULL REFERENCES packages (id) ON DELETE CASCADE,
    ref        text NOT NULL,
    kind       text NOT NULL CHECK (kind IN ('branch', 'tag')),
    version_id uuid NOT NULL REFERENCES versions (id) ON DELETE CASCADE,
    PRIMARY KEY (package_id, ref)
);
CREATE INDEX hf_refs_version_idx ON hf_refs (version_id);

-- Who moved which ref, and when. APPEND ONLY, like dist_tag_events. No foreign
-- keys: history outlives the package and the version (ADR 37).
CREATE TABLE hf_ref_events (
    id          bigserial   PRIMARY KEY,
    repository  text        NOT NULL,
    package     text        NOT NULL,
    ref         text        NOT NULL,
    kind        text        NOT NULL,
    from_commit text,
    to_commit   text,
    actor       text        NOT NULL,
    message     text,
    at          timestamptz NOT NULL DEFAULT now()
);

CREATE FUNCTION hf_ref_events_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'hf_ref_events is append-only'
        USING ERRCODE = 'restrict_violation';
END;
$$;

CREATE TRIGGER hf_ref_events_no_update_or_delete
    BEFORE UPDATE OR DELETE ON hf_ref_events
    FOR EACH ROW EXECUTE FUNCTION hf_ref_events_append_only();

CREATE TRIGGER hf_ref_events_no_truncate
    BEFORE TRUNCATE ON hf_ref_events
    FOR EACH STATEMENT EXECUTE FUNCTION hf_ref_events_append_only();

-- A verified upload waiting for the commit that places it (ADR 37 decision 9).
-- Unexpired rows are a GC root. Nothing writes here until the upload routes.
CREATE TABLE hf_staged_blobs (
    repo_id     uuid        NOT NULL REFERENCES repositories (id) ON DELETE CASCADE,
    blob_digest text        NOT NULL REFERENCES blobs (digest),
    size        bigint      NOT NULL CHECK (size >= 0),
    actor       text        NOT NULL,
    expires_at  timestamptz NOT NULL,
    PRIMARY KEY (repo_id, blob_digest, actor)
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS hf_staged_blobs;
ALTER TABLE remotes DROP COLUMN IF EXISTS allow_gated;
DROP TABLE IF EXISTS hf_ref_events;
DROP FUNCTION IF EXISTS hf_ref_events_append_only();
DROP TABLE IF EXISTS hf_refs;
DROP INDEX IF EXISTS versions_manifest_digest_idx;
ALTER TABLE versions DROP COLUMN IF EXISTS manifest_digest;

-- NOT VALID: the old lists refuse new rows but do not re-check the
-- Hugging Face rows already present, so a rollback succeeds with data in place.
ALTER TABLE subjects DROP CONSTRAINT subjects_kind_check;
ALTER TABLE subjects ADD CONSTRAINT subjects_kind_check
    CHECK (kind IN ('oci-manifest', 'oci-index', 'pypi-dist', 'file', 'npm-tarball')) NOT VALID;

ALTER TABLE repositories DROP CONSTRAINT repositories_protocol_check;
ALTER TABLE repositories ADD CONSTRAINT repositories_protocol_check
    CHECK (protocol IN ('oci', 'pypi', 'npm')) NOT VALID;

-- +goose StatementEnd
