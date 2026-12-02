-- name: RecordProxyUpstreamError :execrows
-- Keeps the latest failure of a proxy repository, written at most once per
-- minute: a row younger than a minute is left alone, so a burst of failures
-- costs one write and the guard holds across replicas. Zero rows affected means
-- throttled (or no such repository).
INSERT INTO proxy_upstream_errors (repository_id, occurred_at, kind, status_code, upstream_host)
SELECT r.id, sqlc.arg('occurred_at')::timestamptz, sqlc.arg('kind')::text, sqlc.narg('status_code')::integer, sqlc.arg('upstream_host')::text
FROM repositories r
WHERE r.name = sqlc.arg('repo') AND r.type = 'proxy'
ON CONFLICT (repository_id) DO UPDATE
SET occurred_at = EXCLUDED.occurred_at,
    kind = EXCLUDED.kind,
    status_code = EXCLUDED.status_code,
    upstream_host = EXCLUDED.upstream_host
WHERE proxy_upstream_errors.occurred_at <= EXCLUDED.occurred_at - interval '1 minute';

-- name: GetProxyUpstreamError :one
SELECT e.occurred_at, e.kind, e.status_code, e.upstream_host
FROM proxy_upstream_errors e
JOIN repositories r ON r.id = e.repository_id
WHERE r.name = $1;
