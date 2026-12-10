-- name: CreateUploadSession :exec
INSERT INTO upload_sessions (id, repo_id, actor, size, hash_state, backend_state)
VALUES (sqlc.arg('id'), sqlc.arg('repo_id'), sqlc.arg('actor'), sqlc.arg('size'),
        sqlc.arg('hash_state'), sqlc.arg('backend_state'));

-- name: GetUploadSession :one
SELECT * FROM upload_sessions WHERE id = $1;

-- name: ClaimUploadSession :one
-- Takes the lease on a session for one request. No row means the session does
-- not exist, belongs to another repository or actor, or is leased: the caller
-- reads it with GetUploadSession to tell which. The repository and actor are in
-- the predicate so that a session of someone else is never even leased.
UPDATE upload_sessions
SET lease_token = sqlc.arg('lease_token'),
    lease_expires_at = now() + (sqlc.arg('lease_seconds')::bigint * interval '1 second')
WHERE id = sqlc.arg('id')
  AND repo_id = sqlc.arg('repo_id')
  AND actor = sqlc.arg('actor')
  AND (lease_token IS NULL OR lease_expires_at <= now())
RETURNING *;

-- name: ExtendUploadLease :execrows
-- A heartbeat while the body streams. No row means the lease was lost.
UPDATE upload_sessions
SET lease_expires_at = now() + (sqlc.arg('lease_seconds')::bigint * interval '1 second')
WHERE id = sqlc.arg('id') AND lease_token = sqlc.arg('lease_token');

-- name: SaveUploadSession :execrows
-- Records the state a request ended in and releases the lease. Fenced by the
-- token: no row means the lease was lost and another replica owns the session.
UPDATE upload_sessions
SET size = sqlc.arg('size'),
    hash_state = sqlc.arg('hash_state'),
    backend_state = sqlc.arg('backend_state'),
    last_active_at = now(),
    lease_token = NULL,
    lease_expires_at = NULL
WHERE id = sqlc.arg('id') AND lease_token = sqlc.arg('lease_token');

-- name: ReleaseUploadLease :execrows
-- Gives the lease back without changing the state, for a request that failed.
UPDATE upload_sessions
SET lease_token = NULL, lease_expires_at = NULL
WHERE id = sqlc.arg('id') AND lease_token = sqlc.arg('lease_token');

-- name: DeleteUploadSession :execrows
-- Fenced by the lease, so that only the request holding it ends the session.
DELETE FROM upload_sessions
WHERE id = sqlc.arg('id') AND lease_token = sqlc.arg('lease_token');

-- name: ClaimIdleUploadSession :one
-- Takes the lease on the longest idle session that nobody holds, for the
-- expiry job to abort. SKIP LOCKED lets several workers expire at once without
-- sharing a session; a leased session is a request in progress and is skipped.
UPDATE upload_sessions
SET lease_token = sqlc.arg('lease_token'),
    lease_expires_at = now() + (sqlc.arg('lease_seconds')::bigint * interval '1 second')
WHERE id = (
    SELECT s.id FROM upload_sessions s
    WHERE s.last_active_at < sqlc.arg('idle_before')
      AND (s.lease_token IS NULL OR s.lease_expires_at <= now())
    ORDER BY s.last_active_at, s.id
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
RETURNING *;

-- name: ListUploadSessionIDs :many
-- Every session there is, for the purge to know which staged state is live.
SELECT id FROM upload_sessions;
