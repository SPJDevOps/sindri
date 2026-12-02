-- +goose Up
-- +goose StatementBegin

-- PEP 592 yanked state, kept per file as PEP 592 keeps it (SIN-121). The columns
-- sit on files, which every protocol shares, but only hosted PyPI files ever set
-- them: a proxy carries yanked through from its cached upstream index, and npm
-- marks a release with versions.deprecated instead. Yanking never moves or
-- deletes bytes and never touches lifecycle state; it only changes how the simple
-- index describes the file. yanked_at IS NOT NULL is the flag; yank_reason is ''
-- when none was given. Additive and nullable: a binary one version back neither
-- names nor needs the columns, and simply serves yanked files as ordinary ones.
ALTER TABLE files
    ADD COLUMN yanked_at  timestamptz,
    ADD COLUMN yank_reason text,
    ADD COLUMN yanked_by  text;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE files
    DROP COLUMN IF EXISTS yanked_by,
    DROP COLUMN IF EXISTS yank_reason,
    DROP COLUMN IF EXISTS yanked_at;

-- +goose StatementEnd
