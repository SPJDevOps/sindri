-- +goose Up
-- +goose StatementBegin

-- Retirements must outlive the packages row (SIN-56). Releasing a claim deletes
-- the packages row, and retired_files.package_id cascaded from it, so a release
-- also freed every version number the name had published and deleted: SIN-52's
-- guarantee undone. The table is now keyed by (repo_id, name) as well, and the
-- package_id link no longer cascades.
--
-- Backward compatible for one version. A v1.8 binary inserts (package_id,
-- version, filename) and conflicts on that triple, and reads by package_id:
--   * package_id stays, now nullable and ON DELETE SET NULL, and the unique
--     index on the old triple is kept (it replaces the primary key), so v1.8's
--     ON CONFLICT clause still has an arbiter;
--   * repo_id and name are nullable for the moment and a BEFORE INSERT trigger
--     fills them from the package row, so a v1.8 insert still succeeds and is
--     still found by the new check;
--   * after a release v1.8 no longer sees the orphaned rows (it keeps the old
--     behaviour); the current binary reads them by (repo_id, name).
ALTER TABLE retired_files DROP CONSTRAINT retired_files_pkey;
ALTER TABLE retired_files ALTER COLUMN package_id DROP NOT NULL;
ALTER TABLE retired_files DROP CONSTRAINT retired_files_package_id_fkey;
ALTER TABLE retired_files ADD CONSTRAINT retired_files_package_id_fkey
    FOREIGN KEY (package_id) REFERENCES packages (id) ON DELETE SET NULL;
ALTER TABLE retired_files ADD COLUMN repo_id uuid REFERENCES repositories (id) ON DELETE CASCADE;
ALTER TABLE retired_files ADD COLUMN name text;

UPDATE retired_files rf
SET repo_id = p.repo_id, name = p.normalized_name
FROM packages p
WHERE p.id = rf.package_id;

CREATE FUNCTION retired_files_fill_name() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.repo_id IS NULL OR NEW.name IS NULL THEN
        SELECT p.repo_id, p.normalized_name INTO NEW.repo_id, NEW.name
        FROM packages p WHERE p.id = NEW.package_id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER retired_files_fill_name BEFORE INSERT ON retired_files
    FOR EACH ROW EXECUTE FUNCTION retired_files_fill_name();

CREATE UNIQUE INDEX retired_files_package_triple_idx ON retired_files (package_id, version, filename);
CREATE UNIQUE INDEX retired_files_name_triple_idx ON retired_files (repo_id, name, version, filename);
CREATE INDEX retired_files_name_filename_idx ON retired_files (repo_id, name, filename);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TRIGGER IF EXISTS retired_files_fill_name ON retired_files;
DROP FUNCTION IF EXISTS retired_files_fill_name();
DROP INDEX IF EXISTS retired_files_name_filename_idx;
DROP INDEX IF EXISTS retired_files_name_triple_idx;
DROP INDEX IF EXISTS retired_files_package_triple_idx;
-- Orphaned rows cannot satisfy the old key.
DELETE FROM retired_files WHERE package_id IS NULL;
ALTER TABLE retired_files DROP COLUMN IF EXISTS name;
ALTER TABLE retired_files DROP COLUMN IF EXISTS repo_id;
ALTER TABLE retired_files DROP CONSTRAINT retired_files_package_id_fkey;
ALTER TABLE retired_files ADD CONSTRAINT retired_files_package_id_fkey
    FOREIGN KEY (package_id) REFERENCES packages (id) ON DELETE CASCADE;
ALTER TABLE retired_files ALTER COLUMN package_id SET NOT NULL;
ALTER TABLE retired_files ADD PRIMARY KEY (package_id, version, filename);

-- +goose StatementEnd
