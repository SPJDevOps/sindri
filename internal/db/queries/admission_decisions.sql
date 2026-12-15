-- name: InsertAdmissionDecisions :copyfrom
INSERT INTO admission_decisions (at, digest, environment, decision, reason, subject, cluster, namespace, workload, placed_in)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);

-- name: DeleteAdmissionDecisionsBefore :execrows
-- At most @max_rows per call, oldest first, so a large backlog is removed in
-- bounded transactions; the caller repeats until fewer were deleted.
DELETE FROM admission_decisions
WHERE id IN (
    SELECT d.id FROM admission_decisions d
    WHERE d.at < @cutoff
    ORDER BY d.at
    LIMIT @max_rows
);

-- name: ListAdmissionDecisionRuns :many
-- Collapses consecutive identical decisions (same digest, environment, answer,
-- reason and caller) into runs, newest first. At most @scan_limit rows are
-- examined, and `scanned` says how many were, so the caller can tell a scan
-- that ran out from one that reached the end. When @scoped is set a row is
-- visible only when its digest is placed in a repository of @repo_ids, by the
-- same definition as CheckPlacement (invariant I2).
WITH scoped AS (
    SELECT d.* FROM admission_decisions d
    WHERE (sqlc.narg('digest')::text IS NULL OR d.digest = sqlc.narg('digest')::text)
      AND (sqlc.narg('decision')::text IS NULL OR d.decision = sqlc.narg('decision')::text)
      AND (sqlc.narg('environment')::text IS NULL OR d.environment = sqlc.narg('environment')::text)
      -- A scoped reader sees an unknown environment's name replaced by a label,
      -- because the name is another caller's input. Filtering by that name must
      -- not match those rows either, or a guessed name would be confirmed
      -- (a filter oracle). Done here so `more` and the cursor stay consistent.
      AND (NOT sqlc.arg('scoped')::bool OR sqlc.narg('environment')::text IS NULL
           OR d.reason <> 'unknown_environment')
      AND (sqlc.narg('before_at')::timestamptz IS NULL
           OR (d.at, d.id) < (sqlc.narg('before_at')::timestamptz, sqlc.narg('before_id')::bigint))
      AND (NOT sqlc.arg('scoped')::bool OR EXISTS (
            SELECT 1
            FROM files f
            JOIN versions v ON v.id = f.version_id
            JOIN packages p ON p.id = v.package_id
            WHERE p.repo_id = ANY(sqlc.arg('repo_ids')::uuid[])
              AND f.blob_digest = d.digest
              AND f.upstream_gone_at IS NULL
            UNION ALL
            SELECT 1
            FROM tags t
            WHERE t.repo_id = ANY(sqlc.arg('repo_ids')::uuid[])
              AND t.target_digest = d.digest
            UNION ALL
            SELECT 1
            FROM repository_blobs rb
            WHERE rb.repo_id = ANY(sqlc.arg('repo_ids')::uuid[])
              AND rb.digest = d.digest
            UNION ALL
            SELECT 1
            FROM versions v
            JOIN packages p ON p.id = v.package_id
            JOIN repositories r ON r.id = p.repo_id
            WHERE p.repo_id = ANY(sqlc.arg('repo_ids')::uuid[])
              AND r.type = 'hosted'
              AND r.protocol = 'huggingface'
              AND v.manifest_digest = d.digest
      ))
    ORDER BY d.at DESC, d.id DESC
    LIMIT sqlc.arg('scan_limit')::int
), keyed AS (
    SELECT s.*,
           jsonb_build_array(s.digest, s.environment, s.decision, s.reason, s.subject,
                             s.cluster, s.namespace, s.workload) AS run_key,
           count(*) OVER () AS scanned
    FROM scoped s
), marked AS (
    SELECT k.*,
           CASE WHEN k.run_key IS NOT DISTINCT FROM
                     lag(k.run_key) OVER (ORDER BY k.at DESC, k.id DESC)
                THEN 0 ELSE 1 END AS brk
    FROM keyed k
), grouped AS (
    SELECT m.*, sum(m.brk) OVER (ORDER BY m.at DESC, m.id DESC) AS grp FROM marked m
), placed AS (
    -- The union of the repositories recorded as placing the run's digest.
    SELECT g.grp, array_agg(DISTINCT u) AS ids
    FROM grouped g CROSS JOIN LATERAL unnest(g.placed_in) AS u
    GROUP BY g.grp
)
SELECT g.grp::bigint AS grp, g.digest, g.environment, g.decision, g.reason, g.subject,
       g.cluster, g.namespace, g.workload,
       count(*)::bigint AS n, min(g.at)::timestamptz AS first_at, max(g.at)::timestamptz AS last_at,
       (array_agg(g.at ORDER BY g.at, g.id))[1]::timestamptz AS oldest_at,
       (array_agg(g.id ORDER BY g.at, g.id))[1]::bigint AS oldest_id,
       max(g.scanned)::bigint AS scanned,
       bool_or(g.placed_in IS NULL OR cardinality(g.placed_in) = 0)::bool AS placed_unknown,
       coalesce(p.ids, '{}'::uuid[])::uuid[] AS placed_ids
FROM grouped g
LEFT JOIN placed p ON p.grp = g.grp
GROUP BY g.grp, g.digest, g.environment, g.decision, g.reason, g.subject,
         g.cluster, g.namespace, g.workload, p.ids
ORDER BY g.grp
LIMIT sqlc.arg('run_limit')::int;

-- name: FirstPlacingRepositoryForDigests :many
-- For each digest, the first repository by name, among those @repo_ids names
-- when @scoped is set, that places it. A digest nothing places is absent.
SELECT x.digest::text AS digest, min(x.name)::text AS repo_name
FROM (
    SELECT f.blob_digest AS digest, r.name, r.id
    FROM files f
    JOIN versions v ON v.id = f.version_id
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE f.blob_digest = ANY(sqlc.arg('digests')::text[])
      AND f.upstream_gone_at IS NULL
    UNION ALL
    SELECT t.target_digest, r.name, r.id
    FROM tags t
    JOIN repositories r ON r.id = t.repo_id
    WHERE t.target_digest = ANY(sqlc.arg('digests')::text[])
    UNION ALL
    SELECT rb.digest, r.name, r.id
    FROM repository_blobs rb
    JOIN repositories r ON r.id = rb.repo_id
    WHERE rb.digest = ANY(sqlc.arg('digests')::text[])
    UNION ALL
    SELECT v.manifest_digest, r.name, r.id
    FROM versions v
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE v.manifest_digest = ANY(sqlc.arg('digests')::text[])
      AND r.type = 'hosted'
      AND r.protocol = 'huggingface'
) x
WHERE NOT sqlc.arg('scoped')::bool OR x.id = ANY(sqlc.arg('repo_ids')::uuid[])
GROUP BY x.digest;

-- name: PlacingRepositoryIDsForDigests :many
-- Every repository, unscoped, that places each digest by the same four
-- branches as FirstPlacingRepositoryForDigests. It decides whether a reader
-- may see who asked about a digest: only when they read all of these.
SELECT DISTINCT x.digest::text AS digest, x.id::text AS repo_id
FROM (
    SELECT f.blob_digest AS digest, r.id
    FROM files f
    JOIN versions v ON v.id = f.version_id
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE f.blob_digest = ANY(sqlc.arg('digests')::text[])
      AND f.upstream_gone_at IS NULL
    UNION ALL
    SELECT t.target_digest, r.id
    FROM tags t
    JOIN repositories r ON r.id = t.repo_id
    WHERE t.target_digest = ANY(sqlc.arg('digests')::text[])
    UNION ALL
    SELECT rb.digest, r.id
    FROM repository_blobs rb
    JOIN repositories r ON r.id = rb.repo_id
    WHERE rb.digest = ANY(sqlc.arg('digests')::text[])
    UNION ALL
    SELECT v.manifest_digest, r.id
    FROM versions v
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE v.manifest_digest = ANY(sqlc.arg('digests')::text[])
      AND r.type = 'hosted'
      AND r.protocol = 'huggingface'
) x;

-- name: AdmissionDecisionSummaryAdmitted :many
-- The latest answer per caller group (cluster, or subject when the caller
-- named no cluster) and environment, kept when it is an approval. With each
-- group, whether any of its rows has no recorded placement, and the union of
-- the recorded placements, so the reader's scope can decide who is shown.
--
-- One grouped pass over the digest's newest 5000 decisions, served by the
-- (digest, at DESC) index. A busy digest (a DaemonSet base image asked on
-- every pod create) has millions of rows, so the page may not read them all.
-- The cost: a caller group absent from the digest's last 5000 decisions drops
-- out of "admitted to", and the hiding rule is computed over that window.
WITH w AS (
    SELECT d.cluster, d.environment, d.subject, d.decision, d.placed_in, d.at, d.id
    FROM admission_decisions d
    WHERE d.digest = sqlc.arg('digest')::text
    ORDER BY d.at DESC, d.id DESC
    LIMIT 5000
)
SELECT coalesce((array_agg(w.cluster ORDER BY w.at DESC, w.id DESC))[1], '')::text AS cluster,
       ((array_agg(w.cluster ORDER BY w.at DESC, w.id DESC))[1] IS NOT NULL)::bool AS has_cluster,
       w.environment::text AS environment,
       (array_agg(w.subject ORDER BY w.at DESC, w.id DESC))[1]::text AS subject,
       max(w.at)::timestamptz AS at,
       bool_or(w.placed_in IS NULL OR cardinality(w.placed_in) = 0)::bool AS placed_unknown,
       coalesce(array_agg(DISTINCT u) FILTER (WHERE u IS NOT NULL), '{}')::uuid[] AS placed_ids
FROM w
LEFT JOIN LATERAL unnest(w.placed_in) AS u ON true
GROUP BY coalesce(w.cluster, ''), w.environment,
         CASE WHEN w.cluster IS NULL THEN w.subject END
HAVING (array_agg(w.decision ORDER BY w.at DESC, w.id DESC))[1] = 'approved'
ORDER BY max(w.at) DESC, w.environment,
         (array_agg(w.cluster ORDER BY w.at DESC, w.id DESC))[1] NULLS LAST,
         (array_agg(w.subject ORDER BY w.at DESC, w.id DESC))[1];

-- name: AdmissionDecisionSummaryRefused :many
-- Today's denials of a digest grouped by environment and reason, read like the
-- admitted query: from the digest's newest 5000 decisions only, so a flooded
-- digest costs a bounded read.
--
-- Every unknown_environment denial collapses into one group whose environment
-- is empty and `collapsed` is set. That environment is whatever string a caller typed, so it is never
-- shown to another reader and never multiplies the page: thousands of distinct
-- strings are one row. The result is capped at 20 groups.
WITH w AS (
    SELECT d.environment, d.reason, d.decision, d.at, d.id
    FROM admission_decisions d
    WHERE d.digest = sqlc.arg('digest')::text
    ORDER BY d.at DESC, d.id DESC
    LIMIT 5000
)
SELECT coalesce(CASE WHEN w.reason = 'unknown_environment' THEN NULL ELSE w.environment END, '')::text AS environment,
       (w.reason = 'unknown_environment')::bool AS collapsed,
       w.reason, count(*)::bigint AS n, max(w.at)::timestamptz AS last_at
FROM w
WHERE w.decision = 'denied'
  AND w.at >= sqlc.arg('since')::timestamptz
GROUP BY CASE WHEN w.reason = 'unknown_environment' THEN NULL ELSE w.environment END, w.reason
ORDER BY max(w.at) DESC, 1, w.reason
LIMIT 20;
