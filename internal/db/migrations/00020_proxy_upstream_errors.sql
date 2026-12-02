-- +goose Up
-- +goose StatementBegin

-- The most recent upstream failure of each proxy repository, for the repository
-- page (SIN-120). remote_cache holds only hits and misses by design (00004), so a
-- 5xx, timeout or truncated body leaves nothing behind; this is where the last
-- one is kept. One row per repository, replaced at most once a minute.
--
-- Only what an operator needs to name the problem: when, what kind, the status
-- code if there was one, and the upstream host. Never a URL, a header or a body
-- (a stored URL may carry credentials). No row is deleted when the upstream
-- recovers: the page shows the error only while it is newer than the last
-- successful fetch in remote_cache.
--
-- Additive: a binary one version back neither names nor needs the table.
CREATE TABLE proxy_upstream_errors (
    repository_id uuid        PRIMARY KEY REFERENCES repositories (id) ON DELETE CASCADE,
    occurred_at   timestamptz NOT NULL,
    kind          text        NOT NULL
        CHECK (kind IN ('status', 'timeout', 'tls', 'truncated', 'invalid', 'network')),
    status_code   integer,
    upstream_host text        NOT NULL,
    CONSTRAINT proxy_upstream_errors_status_kind CHECK (
        (kind = 'status') = (status_code IS NOT NULL)
    )
);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS proxy_upstream_errors;

-- +goose StatementEnd
