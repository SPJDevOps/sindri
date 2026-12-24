# 43. The artifact page assesses the next stage read-only

- **Status:** Accepted (the artifact page's next-stage readiness)
- **Date:** 2026-12-22
- **Relates to:** [ADR 16](0016-lifecycle-gates-and-evidence-in-v1.md),
  [ADR 21](0021-read-only-ui-and-quickstart.md),
  [ADR 29](0029-what-a-scan-covers.md),
  [ADR 36](0036-signature-verification.md),
  [ADR 40](0040-admission-decisions-are-recorded.md)

## Context

The artifact page shows whether the next stage's gates would pass, so a reader can
see what blocks a promotion before calling the API. That assessment must run the
same gates a promotion runs, including signature verification, without changing
the ledger, evidence, or an admission decision: the UI is read-only (ADR 21), and a
newly recorded verification or a recorded decision would turn a page view into a
write.

The decision endpoint cannot serve this question. `Service.Decide` answers only
whether a digest is approved for one environment, and every answered decision is
recorded in `admission_decisions` (ADR 40). Serving readiness through it would
either write on every page view or add an unrecorded path through the endpoint,
weakening the decision log's rule that every answer is recorded.

## Decision

- **`lifecycle.Service.AssessPromotion`** evaluates one target (digest, repository,
  stage) through the same target validation and gate evaluation as promotion,
  with recording disabled. It returns an `Assessment` naming the stage, the missing
  evidence, the gate violations, and one `GateOutcome` per gate in definition order
  so the page can show every pass and failure, not just the first.
- **Signature verification is read-only.** The verifier still runs, because a
  signature gate cannot be assessed without it, but a verified result is not
  recorded as evidence. A verifier failure on this path becomes a failing gate
  reason rather than a server error, so an object-store or verifier problem cannot
  hide the whole artifact page; promotion still fails closed on the same error.
- **The timeline is derived from existing records.** Published comes from
  `subjects.created_at`, evidence and Sindri scans from `evidence`, and approvals
  and revocations from `lifecycle_events`. A new event table would duplicate what
  the ledger and evidence already hold. The page filters ledger events and
  repository-scoped evidence to repositories the caller may read, and pages one
  cursor-ordered query at 20 entries with an htmx "load more" partial.
- **`Assessment` reports a refusal; it does not write.** The page view is covered
  by an integration test that counts `lifecycle_events`, `admission_decisions`,
  and `evidence` before and after loading the artifact page and its timeline
  partial.

## Rejected

- **Adding an unrecorded query mode to `/api/v1/decisions`.** The decision log
  would depend on a parameter to stay complete, and the endpoint answers approval,
  not gate readiness.
- **A dry-run flag on `Promote`.** Promotion writes ledger entries and evidence in
  its transaction; sharing the write path makes an accidental write one flag away,
  and a page view has no actor or reason to record.
- **Rendering only the first refusal.** The page must show every gate's pass or
  fail and reason; a single `GateError` hides gates that would also block.
- **A separate timeline event table.** Publishing and evidence attachment have no
  event writer, and deriving them from their records keeps the read side from
  inventing history or requiring backfill.

## Consequences

- Gate evaluation code is shared by promotion and assessment; a change to gates
  changes both, as it should. Recording is an explicit parameter on the paths that
  can write.
- The timeline query unions three sources. New derived event kinds need a new
  branch and a fixed sort rank so existing cursors stay stable.
- **When the next stage has a signature gate, full signature verification (object-store
  reads of up to `MaxCandidates` bundles plus the Sigstore crypto) runs on every
  artifact page view** — nothing is cached, so each request pays the object-store
  reads and the crypto. The scale test counts queries only, so it does not notice
  this cost. The alternative — loading the "Next stage" block as a lazy htmx partial
  — was rejected to keep the block in the first render; the trade-off is recorded here.
- An unverifiable signature shows as a failing gate on the page; the page still
  loads, and the operator sees a reason instead of a 500.
