-- name: InsertAdmissionDecisions :copyfrom
INSERT INTO admission_decisions (at, digest, environment, decision, reason, subject, cluster, namespace, workload)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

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
