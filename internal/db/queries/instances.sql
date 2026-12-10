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
