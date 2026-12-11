-- name: InsertAdmissionDecisions :copyfrom
INSERT INTO admission_decisions (at, digest, environment, decision, reason, subject, cluster, namespace, workload)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: DeleteAdmissionDecisionsBefore :execrows
DELETE FROM admission_decisions WHERE at < @cutoff;
