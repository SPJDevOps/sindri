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
