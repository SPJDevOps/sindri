# Decisions view (SIN-148, PR 4 of Sprint 20) — design

Approved 2026-12-14.

## Intent

The sprint goal: a kind cluster refuses an unapproved image and admits it after
promotion, *with the decision visible in the UI*. PR 2 records every answer of
`GET /api/v1/decisions` in `admission_decisions`; PR 3 made the admission webhook
call it with cluster, namespace, and workload. Nothing reads the table yet. This
PR shows it, so that a person holding a refused deployment's event can find the
same sentence in Sindri and see why.

## Goals

- A **Decisions page**, `/ui/decisions`, newest first, for every signed-in user.
- A **Deployments section on the artifact page**: where this digest was admitted,
  and how often it was refused today.
- A refusal reads as the exact sentence the cluster's event shows
  (`lifecycle.RefusalMessage`).

## Non-goals

- No JSON listing of the decision log in `/api/v1`. `GET /decisions` is unchanged.
- No new recording, columns, or migration. The table from PR 2 is enough.
- No live updates; the page is rendered on request like every other page.

## Anti-goals

- A reader learning about a digest they could not otherwise see. Deduplication
  puts every tenant's digests in one table; scoping must be by placement (I2).
- The page becoming a write path or needing inline script (ADR 21).

## Constraints

- **Scoping (ADR 18, I2).** `admission_decisions` has no repository column. A
  non-admin sees a decision only when its digest is placed (file, tag, or
  `repository_blobs`, as `CheckPlacement` defines it) in at least one repository
  they may read. An administrator sees every row, including digests placed
  nowhere (someone asked about an image Sindri does not hold).
- The artifact page section appears only after the page's existing placement
  check, like every other section.
- Every route has a named case in `TestUI_EveryRouteHasAnAuthorizationCase`.
- CSP `'self'` only; templates carry no inline script, style, or handlers.
- Reads go through sqlc queries; no ad-hoc SQL.

## Approaches considered

1. **Readable-repository ids passed to one SQL query, collapse in SQL** (picked).
   The handler computes the readable repository ids (admin: no filter), the query
   filters with `EXISTS` over the three placement kinds, and a gaps-and-islands
   window groups runs of identical consecutive decisions. Paging and the run
   counts stay correct across pages, and the database does the work once.
2. **Filter and collapse in Go per page.** Simpler SQL, but a page of 50 raw rows
   can shrink to a handful after filtering and collapsing, and a run split by a
   page boundary shows twice. Rejected.
3. **Add a repository column at record time.** The decision endpoint does not
   know a repository (a digest may be placed in many), and it would need a
   migration and a backfill. Rejected.

## Design

### `/ui/decisions`

- Header nav gains **Decisions**, for every signed-in user, after Repositories.
- Filters as GET links, like the delivery log: decision (`all`, `denied`,
  `approved`) and environment (the configured stages, plus whatever appears).
  Unknown filter values fall back to all.
- Columns: time (relative, with the absolute time as title), caller
  (`cluster / namespace / workload` when present, else the subject), digest
  (shortened; linked to the artifact page in the first readable repository where
  it is placed, otherwise plain text), environment, answer.
- An approval is neutral. A denial is red and shows `RefusalMessage` as the
  answer.
- A run of consecutive rows (ordered by time) that share digest, environment,
  decision, reason, subject, cluster, namespace, and workload collapses into one
  row: the newest time, and `×N` when N > 1. This applies to approvals too
  (a webhook re-asks on every pod), which keeps the page readable; the ticket
  names denials, and collapsing both is the builder's call recorded here.
- 50 collapsed rows per page with htmx "load more", as the other lists do.
- Empty state: "No decisions recorded yet. They appear when a cluster or CI asks
  `GET /api/v1/decisions`." with a link to the admission guide.

### Artifact page, "Deployments" section

Shown when at least one decision exists for the digest; scoped by the page's own
placement check (the caller already proved they can read the digest here).

- One line per (cluster, environment) that was **approved** in the retention
  window: "admitted to **kind-a** for **prod**, last asked 3 minutes ago". This
  answers "where is this running?". Approvals without a cluster (CI) appear as
  "approved for prod to **subject**, last asked …".
- One line per (environment, reason) **denied since midnight UTC**: "refused 4
  times today for prod: sha256:… is not approved for prod".
- A link to `/ui/decisions?digest=…` for the full history (the decisions page
  accepts a `digest` filter, validated as a `model.Digest`; an unreadable digest
  shows the same empty list as one never asked about).

### Queries (sqlc, `internal/db/queries/admission_decisions.sql`)

- `ListAdmissionDecisionRuns`: optional `repo_ids uuid[]` (NULL = admin),
  optional decision, environment, digest; `before` cursor and limit; returns
  collapsed runs with `count`, `first_at`, `last_at`.
- `AdmissionDecisionSummary` for one digest: approved groups by
  (cluster, environment, subject when cluster is NULL) with `max(at)`; denied
  groups by (environment, reason) since a cutoff with `count(*)`.
- The placement `EXISTS` mirrors `CheckPlacement`'s three branches, by
  `repo_id = ANY(@repo_ids)`. Covered by the existing `(digest, at DESC)` and
  `(at DESC)` indexes; the scale test seeds decisions to confirm the page stays
  inside the UI's existing time budget.

### Tests

- Integration: a reader of repository A does not see decisions about a digest
  placed only in B, on the page, through the `digest` filter, or on B's
  artifact page; an admin sees a digest placed nowhere.
- Integration: runs collapse with the right count, and a different caller or
  reason breaks a run.
- Unit: the refusal sentence on the page equals `lifecycle.RefusalMessage`.
- Route-walk case for `/decisions`; CSP and template tests cover the new page
  automatically.
- Docs: `docs/kubernetes-admission.md` gains a short "See it in the UI" section;
  the kind gate (`scripts/admission-gate.sh`) asserts the refused and then
  admitted digest appear on `/ui/decisions`.

## Left to the builder

Template markup and CSS within the existing design tokens (`web/DESIGN.md`), the
exact relative-time wording, and the presenter structs.
