-- name: UpsertInstanceHeartbeat :exec
INSERT INTO instances (id, host, mode, version, config_hash, started_at, last_seen_at)
VALUES (@id, @host, @mode, @version, @config_hash, @started_at, now())
ON CONFLICT (id) DO UPDATE
SET host         = EXCLUDED.host,
    mode         = EXCLUDED.mode,
    version      = EXCLUDED.version,
    config_hash  = EXCLUDED.config_hash,
    last_seen_at = now(),
    stopped_at   = NULL;

-- name: MarkInstanceStopped :exec
UPDATE instances SET stopped_at = now() WHERE id = @id;

-- name: DeleteInstancesNotSeenSince :execrows
DELETE FROM instances WHERE last_seen_at < @cutoff;

-- name: InsertFingerprintKey :exec
-- The first process to start wins; the others read the winner's key back.
INSERT INTO fingerprint_key (singleton, key) VALUES (true, @key)
ON CONFLICT (singleton) DO NOTHING;

-- name: GetFingerprintKey :one
SELECT key FROM fingerprint_key WHERE singleton;

-- name: ListInstances :many
-- Every instance seen in the last 24 hours, live ones first. An instance is
-- live while it has not stopped and its heartbeat is under 45 seconds old: three
-- missed beats at the default 15 s.
SELECT id, host, mode, version, config_hash, started_at, last_seen_at, stopped_at,
       (stopped_at IS NULL AND last_seen_at > now() - interval '45 seconds')::boolean AS live
FROM instances
WHERE last_seen_at > now() - interval '24 hours'
ORDER BY live DESC, host, id;

-- name: ListRunningJobOwners :many
-- The running jobs and who holds them. The UI matches lease_owner to an
-- instance id: a worker lane's owner is the instance id plus a lane suffix.
SELECT id, kind, lease_owner, started_at
FROM jobs
WHERE state = 'running' AND lease_owner IS NOT NULL
ORDER BY started_at, id;

-- name: CountLiveInstances :many
-- Live instances grouped for the sindri_instances gauge and the mismatch check.
SELECT mode, version, config_hash, count(*)::bigint AS instances
FROM instances
WHERE stopped_at IS NULL AND last_seen_at > now() - interval '45 seconds'
GROUP BY mode, version, config_hash;
