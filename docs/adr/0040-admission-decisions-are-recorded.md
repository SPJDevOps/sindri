# 40. Admission decisions are recorded, asynchronously and best effort

- **Status:** Accepted (decision log); the webhook half is added by the change that ships it
- **Date:** 2026-12-11
- **Relates to:** [ADR 16](0016-lifecycle-gates-and-evidence-in-v1.md),
  [ADR 18](0018-authentication-and-rbac-in-v1.md),
  [ADR 20](0020-queue-table-and-background-worker.md),
  [ADR 39](0039-shared-upload-sessions-split-serve-modes-and-several-replicas.md)

## Context

`GET /api/v1/decisions` answers "is exactly this digest approved for this
environment?" for CI and, from M14, for a Kubernetes admission webhook. The answer
is computed from the ledger and forgotten. An operator cannot ask what was refused
in a cluster yesterday, or which workload asked about a digest that was later
revoked. The Decisions view and the webhook's audit story both need the answers
kept. The endpoint is on the deployment hot path, so keeping them must not make it
slower or less available.

## Decision

- **Every answered decision is recorded**, whoever asked: CI and the webhook alike.
  A record is `at`, `digest`, `environment`, `decision`, `reason`, the caller's
  `subject`, and the optional `cluster`, `namespace` and `workload` the caller
  named in query parameters. The parameters are validated (at most 253 characters
  of letters, digits and `-_.:/`) and never change the answer. A request that is an
  error (malformed digest, bad parameter, database failure) records nothing.
- **Storage is `admission_decisions`** (migration 00030): append-only, indexed on
  `(digest, at DESC)` and `(at DESC)`. It is observation. The answer is always
  computed from `lifecycle_current`, never read back from the log.
- **`lifecycle.Service.Decide` hands the record to a `DecisionRecorder`** after it
  has computed the answer. `lifecycle` defines the interface and the buffered
  implementation, so the dependency still points inward; the API passes the
  caller's identity in as a parameter, because `lifecycle` does not know about
  requests.
- **The recorder is a bounded channel and one goroutine.** The goroutine writes
  with `CopyFrom` every second or every 200 records. When the buffer (4096) is
  full, the record is dropped and `sindri_decision_records_dropped_total` counts
  it; a batch whose write fails is dropped and counted the same way. The decision
  is never blocked or failed by its own log. The buffer is lost on a crash.
- **That buffer is a sanctioned per-process cache under ADR 39's rule**: it holds
  observation, not state another replica must see, and a decision's correctness
  never depends on it. Every serve mode runs the recorder; a worker-only process
  answers no decision, so its recorder stays idle. It is flushed on shutdown,
  before the database pool closes, with a write context that outlives the
  cancelled serve context.
- **Retention is a step of `purge_uploads`**: rows older than
  `worker.retention.decisions` (default 30 days, at least 1 hour) are deleted. It
  is a server-level setting because it is storage the operator pays for, not
  repository policy. A failing step is joined with the others, as in ADR 39.
- **One refusal sentence.** `lifecycle.RefusalMessage` turns a decision into the
  sentence the webhook, the UI and the docs show, so the three never word it
  differently.

## Rejected

- **A synchronous insert on the hot path.** Puts a write, and a failure mode, in
  front of every deployment, and a slow Postgres would slow admission. The point
  of a decision endpoint that fails closed is that it stays fast.
- **Going through the `jobs` queue table.** One row per decision to record a
  decision is a second write on the same hot path, and the queue's retries, leases
  and history are the wrong shape for an append-only log.
- **Recording only denials, or only the webhook's calls.** CI's approvals are
  part of "who asked about this digest", and a log that omits half the callers
  cannot answer it.
- **A durable buffer (a file, or a spool table).** More machinery for
  a log whose loss on a crash costs a few seconds of observation, and which the
  drop counter already makes visible.
- **Blocking when the buffer is full.** Trades the log's completeness for the
  decision's latency, the wrong way round.

## Consequences

- A crash or a full buffer loses decisions silently except for the counter. An
  alert on `sindri_decision_records_dropped_total` is the operator's check; the log
  is not an audit trail of record, and the ledger (`lifecycle_events`) remains one.
- Subjects are recorded as they came from the token, so the table holds user
  names; retention bounds how long.
- The table grows with admission traffic. At the default 30 days a cluster that
  asks ten times a second keeps about 26 million rows, which the two indexes and
  the hourly purge handle; retention is the knob.
