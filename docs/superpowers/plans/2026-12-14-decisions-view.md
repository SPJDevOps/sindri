# Decisions view Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Show the recorded admission decisions in the UI: a `/ui/decisions` page and a Deployments section on the artifact page, scoped by placement (SIN-148, PR 4 of Sprint 20).

**Architecture:** `internal/lifecycle` owns the decision log, so it gains the read side: two sqlc queries over `admission_decisions` (collapsed runs, and a per-digest summary), filtered by an optional set of readable repository ids through the three placement kinds. `internal/ui` computes the readable ids with `auth.Authorize`, calls lifecycle, and renders. No migration.

**Tech Stack:** Go, sqlc + pgx/v5, html/template + htmx, testcontainers (`testsupport.MigratedDB`).

**Spec:** `docs/superpowers/specs/2026-12-14-decisions-view-design.md`

## Global Constraints

- Branch `m14-decisions-view`. Commit messages: `feat(ui): … (SIN-148, PR 4 of 4)`, ending with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
- Scoping: a non-admin sees a decision only when its digest is placed in a repository they may read. Placement means the three branches of `CheckPlacement` in `internal/db/queries/placement.sql:303`: a `files` row (via versions → packages, `upstream_gone_at IS NULL`), a `tags` row (`target_digest`), or a `repository_blobs` row. An administrator sees every row.
- The UI decides readability only through `readable(r, repo)` (`auth.Authorize`). Never by name matching in SQL.
- A refusal's text is `lifecycle.RefusalMessage(lifecycle.Decision{Digest, Environment, Reason})`, verbatim.
- An approval is neutral; a denial carries the existing danger styling (reuse a class from `web/static/sindri.css`; no new colour tokens).
- Templates: no inline script, style, or event handlers; any form is GET.
- Page size 50 collapsed rows (`pageSize`); the run query scans at most 5,000 raw rows per page (`decisionScanLimit`).
- "Today" means since 00:00 UTC.
- Context first, wrapped errors, table-driven tests with behaviour names, digests as `model.Digest`.

## Review Focus

1. **A non-admin who reads A, and a digest placed only in B.** Expected: absent from `/ui/decisions`, from `/ui/decisions?digest=…`, and B's artifact page is already a 404. Pinned in Task 1 (query) and Task 2 (page).
2. **A digest that was placed and then deleted** (a `files` row with `upstream_gone_at` set, or a tag moved away). Expected: a non-admin no longer sees its decisions; the query reuses the placement definition. Pinned in Task 1.
3. **A malformed `digest`, `decision`, or `env` query value.** Expected: a malformed digest is a 404-free empty list (same as never asked), unknown `decision` falls back to all, and nothing reaches SQL unparsed. Pinned in Task 2.
4. **A run longer than one page, or a page boundary inside a run.** Expected: the last run of a full page is dropped and fetched next time, so a run is never shown twice for runs shorter than the scan limit. Pinned in Task 1.
5. **A digest whose latest decision for a cluster is a denial after earlier approvals** (stage revoked). Expected: the artifact page does not say "admitted to" that cluster; the refusal line shows instead. Pinned in Task 3.

---

### Task 1: Read side of the decision log

**Files:**
- Modify: `internal/db/queries/admission_decisions.sql` (append two queries), regenerate `internal/db/admission_decisions.sql.go` with `make generate`
- Create: `internal/lifecycle/decisionread.go`
- Test: `internal/lifecycle/decisionread_integration_test.go` (`//go:build integration`)

**Interfaces:**
- Produces (in `internal/lifecycle`):

```go
// DecisionFilter narrows ListDecisionRuns. RepoIDs nil means every row (an
// administrator); an empty non-nil slice means none.
type DecisionFilter struct {
	RepoIDs     []string
	Digest      *model.Digest
	Decision    string // "", "approved", or "denied"
	Environment string // "" for all
	Before      *DecisionCursor
	Limit       int // runs
}

type DecisionCursor struct {
	At time.Time
	ID int64
}

// DecisionRun is consecutive identical decisions, newest first.
type DecisionRun struct {
	Digest      model.Digest
	Environment string
	Approved    bool
	Reason      string
	Subject     string
	Cluster, Namespace, Workload string // "" when the caller did not say
	Count       int64
	FirstAt, LastAt time.Time
	// Repository is the first readable repository, by name, that places the
	// digest ("" when none does): where the page links the digest.
	Repository string
	// Oldest is the run's oldest row, the cursor for the next page.
	Oldest DecisionCursor
}

// Message is RefusalMessage for this run.
func (r DecisionRun) Message() string

// ListDecisionRuns returns up to f.Limit runs and whether more exist.
func (s *Service) ListDecisionRuns(ctx context.Context, f DecisionFilter) (runs []DecisionRun, more bool, err error)

type Admitted struct {
	Cluster, Environment, Subject string // Subject set only when Cluster is ""
	LastAt time.Time
}

type Refused struct {
	Environment, Reason string
	Count               int64
	LastAt              time.Time
}

// DecisionSummary is for an artifact page, whose caller has already passed
// the placement check: groups whose latest decision is an approval, and
// denials since `since` grouped by environment and reason.
func (s *Service) DecisionSummary(ctx context.Context, d model.Digest, since time.Time) (admitted []Admitted, refused []Refused, err error)

// Message on Refused is RefusalMessage for that digest and environment.
func (r Refused) Message(d model.Digest) string
```

- [ ] **Step 1: Write the failing integration tests** in `decisionread_integration_test.go`, seeding rows with `db.InsertAdmissionDecisions` and placements through the registry (see `internal/lifecycle/lifecycle_integration_test.go` for how subjects are pushed):
  - `TestListDecisionRuns_CollapsesConsecutiveIdenticalDecisions`: 3 identical denials, then 1 approval, then 2 identical denials, newest first → 3 runs with counts `2, 1, 3`.
  - `TestListDecisionRuns_ADifferentCallerOrReasonBreaksARun`: same digest/env/decision, cluster `a` then `b` → 2 runs.
  - `TestListDecisionRuns_NonAdminSeesOnlyDigestsPlacedInReadableRepositories`: digest X placed in A, Y in B, Z nowhere; `RepoIDs=[A]` → only X; `RepoIDs=nil` → X, Y, Z; `RepoIDs=[]` → none.
  - `TestListDecisionRuns_AnUpstreamGoneFileIsNoLongerAPlacement`: X placed only by a file then marked `upstream_gone_at` → hidden for `RepoIDs=[A]`.
  - `TestListDecisionRuns_PagesWithoutRepeatingARun`: 60 alternating runs, `Limit=50` → 50 runs, `more=true`; next call with `Before=runs[49].Oldest` → 10 runs, `more=false`, none equal to a run of page 1.
  - `TestListDecisionRuns_FiltersByDecisionEnvironmentAndDigest`.
  - `TestListDecisionRuns_LinksTheFirstReadablePlacingRepository`: X placed in `b-repo` and `a-repo`, `RepoIDs=[b-repo]` → `Repository == "b-repo"`; admin → `"a-repo"`.
  - `TestDecisionSummary_AdmittedOnlyWhereTheLatestDecisionApproves`: cluster `k1` approved then denied, `k2` approved, CI subject `ci:build` approved without cluster → admitted = `k2/prod` and `ci:build/prod`; refused = `prod/not_approved ×1`.
  - `TestDecisionSummary_CountsRefusalsSinceTheCutoffOnly`.
- [ ] **Step 2: Run** `go test -tags integration ./internal/lifecycle -run 'DecisionRuns|DecisionSummary'` → FAIL (undefined).
- [ ] **Step 3: Write the queries** `ListAdmissionDecisionRuns :many` and `AdmissionDecisionSummaryAdmitted :many` / `AdmissionDecisionSummaryRefused :many`. The runs query, in this shape (sqlc.narg for optional args; `@repo_ids::uuid[]` with a `@scoped::bool` flag so nil vs empty is explicit):

```sql
WITH scoped AS (
  SELECT d.* FROM admission_decisions d
  WHERE (sqlc.narg('digest')::text IS NULL OR d.digest = sqlc.narg('digest'))
    AND (sqlc.narg('decision')::text IS NULL OR d.decision = sqlc.narg('decision'))
    AND (sqlc.narg('environment')::text IS NULL OR d.environment = sqlc.narg('environment'))
    AND (sqlc.narg('before_at')::timestamptz IS NULL
         OR (d.at, d.id) < (sqlc.narg('before_at'), sqlc.narg('before_id')::bigint))
    AND (NOT @scoped::bool OR EXISTS (<three placement branches, repo_id = ANY(@repo_ids::uuid[])>))
  ORDER BY d.at DESC, d.id DESC
  LIMIT @scan_limit
), marked AS (
  SELECT s.*, CASE WHEN (digest, environment, decision, reason, subject, cluster, namespace, workload)
      IS NOT DISTINCT FROM lag((digest, environment, decision, reason, subject, cluster, namespace, workload))
      OVER (ORDER BY at DESC, id DESC) THEN 0 ELSE 1 END AS brk
  FROM scoped s
), grouped AS (
  SELECT m.*, sum(brk) OVER (ORDER BY at DESC, id DESC) AS grp FROM marked m
)
SELECT grp, digest, environment, decision, reason, subject, cluster, namespace, workload,
       count(*) AS n, min(at) AS first_at, max(at) AS last_at,
       (array_agg(at ORDER BY at, id))[1] AS oldest_at,
       (array_agg(id ORDER BY at, id))[1] AS oldest_id,
       max(scanned) AS scanned
FROM (SELECT g.*, count(*) OVER () AS scanned FROM grouped g) grouped
GROUP BY grp, digest, environment, decision, reason, subject, cluster, namespace, workload
ORDER BY grp
LIMIT @run_limit;
```

  The placing repository is a second query, `ListPlacingRepositories :many (digests text[], scoped bool, repo_ids uuid[]) → (digest, repo_name)`, returning the minimum name per digest. Call it once per page, not once per row. Summary admitted: `DISTINCT ON (coalesce(cluster,''), environment, CASE WHEN cluster IS NULL THEN subject END) … ORDER BY …, at DESC, id DESC`, keep rows where `decision = 'approved'`. Summary refused: `decision = 'denied' AND at >= @since GROUP BY environment, reason`.
- [ ] **Step 4: Implement `ListDecisionRuns`** in `decisionread.go`. Ask for `run_limit = f.Limit + 1`. If more than `f.Limit` runs come back, return the first `f.Limit` and `more=true`. Each of those is followed by another run in the scan, so none of them is cut off. Otherwise, if `scanned == decisionScanLimit` (5,000), the oldest run may continue beyond the scan. In that case set `more=true` and drop that run, unless it is the only one: a single run longer than 5,000 rows is shown in parts, and that's acceptable. Parse `digest` with `model.ParseDigest`. A row that fails to parse is an impossible state, so return an error and don't skip the row. Use `nil RepoIDs` → `scoped=false`.
- [ ] **Step 5: Implement `DecisionSummary`** with the two summary queries.
- [ ] **Step 6: Run** the Step 2 command → PASS; `make generate && git diff --exit-code internal/db` is clean after generation is committed.
- [ ] **Step 7: Commit** `feat(lifecycle): read the decision log as collapsed runs, scoped by placement (SIN-148, PR 4 of 4)`.

### Task 2: The Decisions page

**Files:**
- Create: `internal/ui/decisions.go`, `web/templates/decisions.html`
- Modify: `internal/ui/ui.go` (route `r.Get("/decisions", h.decisions)`, `pageFiles`, `chrome.NavDecisions` + `nav()`), `web/templates/layout.html` (`navlinks`: Decisions after Repositories, for everyone), `web/static/sindri.css` only if a needed class is missing
- Modify: `internal/testsupport/seed.go` (seed 50,000 decisions over the seeded digests, about 1 in 5 denied, half with a cluster, runs of 1–20; record `Decisions int` in `SeedInfo`)
- Test: `internal/ui/decisions_integration_test.go`, `internal/ui/ui_integration_test.go` (route-walk case), `internal/ui/templates_test.go` + goldens `decisions.golden.html`, `decisions-empty.golden.html`, regenerated `header-*.golden.html`, `internal/ui/scale_integration_test.go` (two pages)

**Interfaces:**
- Consumes: `lifecycle.(*Service).ListDecisionRuns`, `DecisionFilter`, `DecisionRun`, `DecisionCursor` from Task 1.
- Produces: `const decisionsHref = Prefix + "/decisions"`; `func decisionsLink(d model.Digest) string` (`decisionsHref + "?digest=" + escaped`), used by Task 3.

- [ ] **Step 1: Write the failing tests:**
  - Route walk: add `"/decisions": {path: "/ui/decisions"}` (every signed-in user gets 200).
  - `TestDecisions_ReaderSeesOnlyDecisionsAboutDigestsTheyMayRead`: record a denial for a digest in team-b and one in team-a. Alice (team a) sees the team-a sentence and not the team-b digest. `?digest=<team-b digest>` as alice renders the empty list with 200.
  - `TestDecisions_AdminSeesADigestPlacedNowhere`.
  - `TestDecisions_ADenialShowsTheRefusalSentenceAndACount`: 4 identical denials → body contains `lifecycle.RefusalMessage(...)` once and `×4`.
  - `TestDecisions_MalformedFiltersFallBackSafely`: `?decision=bogus` → all rows; `?digest=nope` → 200 with the empty state; `?env=` unknown → empty list, 200.
  - `TestDecisions_LoadMoreContinuesAfterTheLastRun`: 60 runs; the HX partial at the `More` href returns the remaining 10.
  - Golden cases `decisions` (one approval with cluster/namespace/workload, one CI approval with only a subject, one denial ×12 linked to an artifact, one denial for a digest with no readable placement as plain text) and `decisions-empty`.
  - Scale pages: `{"decisions", "admin", "/ui/decisions", N}` and `{"decisions-reader", <the seeded non-admin user>, "/ui/decisions", N}`. Set N to the query count measured with this page's queries; the constant must not depend on rows.
- [ ] **Step 2: Run** `go test ./internal/ui -run TestTemplates` and `go test -tags integration ./internal/ui -run 'Decisions|RouteWalk|EveryRoute|Scale'` → FAIL.
- [ ] **Step 3: Implement `func (h *handler) decisions(w http.ResponseWriter, r *http.Request)`** in `decisions.go`.
  - Admins get `RepoIDs=nil`. Everyone else gets the ids of `h.opts.Registry.AllRepositories` filtered by `readable`.
  - `digest`: parse with `model.ParseDigest`. A parse failure renders the empty state and does not call lifecycle.
  - `decision`: must be one of `approved` or `denied`, otherwise all.
  - `env`: passed through as is.
  - `before`: the cursor encoded as `<unix-nanos>.<id>`. One that doesn't parse is ignored.
  - Environment filter links: the names from `h.opts.Lifecycle.ListStages`, plus the current `env` value if it isn't among them.
  - Partial `"decision-rows"` for htmx "load more", same pattern as `package.html:117`.
  - Breadcrumb `decisions`.
  - Empty state: `No decisions recorded yet. They appear when a cluster or CI asks GET /api/v1/decisions.` with a link to `{{.DocsURL}}` + the admission guide page when `DocsURL` is set.
- [ ] **Step 4: Template** `decisions.html`.
  - Table columns: When (`ago`), Caller (`cluster / namespace / workload` with empty parts omitted, else Subject), Digest (shortened, a link to `artifactHref(run.Repository, "", run.Digest)` when Repository ≠ ""), Environment, Answer.
  - A denied row gets the danger class, and its Answer is `run.Message()`.
  - Show `×N` when Count > 1.
- [ ] **Step 5: Seed and scale.** Update the seed, then run the scale test. If the reader page's p95 goes over the 200 ms budget, add an index in a new migration `00031_admission_decisions_scope.sql`, but only if `EXPLAIN` shows it would help. Don't add one speculatively.
- [ ] **Step 6: Run** both commands from Step 2 with `-update` once for the goldens. Review the golden diff by eye, then run them again without `-update` → PASS.
- [ ] **Step 7: Commit** `feat(ui): a Decisions page, collapsed and scoped by placement (SIN-148, PR 4 of 4)`.

### Task 3: Deployments on the artifact page

**Files:**
- Modify: `internal/ui/pages.go` (`artifactPage` gains `Deployments *deploymentsPanel`, filled after the placement check, next to `Deliveries` at `pages.go:934`), `internal/ui/decisions.go` (`deploymentsPanel` and its builder), `web/templates/artifact.html`
- Test: `internal/ui/decisions_integration_test.go`, `internal/ui/templates_test.go` + golden `artifact-deployments.golden.html`

**Interfaces:**
- Consumes: `lifecycle.(*Service).DecisionSummary`, `Admitted`, `Refused`, `Refused.Message`; `decisionsLink` from Task 2.
- Produces: `type deploymentsPanel struct { Admitted []lifecycle.Admitted; Refused []refusedLine; HistoryHref string }`, `nil` when both lists are empty.

- [ ] **Step 1: Write the failing tests:**
  - `TestArtifact_DeploymentsSaysWhereADigestWasAdmitted`: approval from cluster `kind-a` for `prod` → body contains `admitted to` + `kind-a` + `prod`.
  - `TestArtifact_DeploymentsCountsTodaysRefusals`: 4 denials today and 1 yesterday → `refused 4 times today for prod` and the `RefusalMessage` sentence.
  - `TestArtifact_DeploymentsOmitsAClusterWhoseLatestAnswerIsADenial` (Review Focus 5).
  - `TestArtifact_NoDeploymentsSectionWithoutDecisions`.
  - Golden `artifact-deployments`.
- [ ] **Step 2: Run** `go test -tags integration ./internal/ui -run 'Artifact_.*Deployments'` → FAIL.
- [ ] **Step 3: Implement it.**
  - Call `DecisionSummary(ctx, digest, midnightUTC(now))` only on the branch where the page has passed the placement check.
  - Section heading "Deployments".
  - Wording, with `ago`:
    - "admitted to **{cluster}** for **{env}**, last asked {ago}"
    - "approved for **{env}** to **{subject}**, last asked {ago}"
    - "refused {n} time(s) today for **{env}**: {message}"
  - End the section with a link "All decisions about this digest" → `HistoryHref`.
- [ ] **Step 4: Run** the Step 2 command and `go test ./internal/ui -run TestTemplates` (`-update` once, review, rerun) → PASS.
- [ ] **Step 5: Commit** `feat(ui): where a digest was admitted and refused, on its artifact page (SIN-148, PR 4 of 4)`.

### Task 4: Docs and the kind gate

**Files:**
- Modify: `docs/kubernetes-admission.md` (section "See decisions in the UI": the page, the artifact section, the scoping rule in one sentence, that rows live for `worker.retention.decisions`), `docs/adr/0040-admission-decisions-are-recorded.md` (a short "Read side" note: scoping by placement at read time, the rejected repository column, the 5,000-row scan bound), `scripts/admission-gate.sh`.

- [ ] **Step 1: Gate.** After the refusal step, `curl -fsS -H "Authorization: Bearer ${SINDRI_TOKEN}" "${SINDRI_URL}/ui/decisions?digest=${DIGEST}"`. Assert it contains `is not approved for prod`. After promotion, assert it contains `is approved for prod` (or the approved row's caller). Fail with `fail "…"` like the other steps. The async recorder flushes every 1 s, so retry up to 5 s.
- [ ] **Step 2: Run** `make docs` → 0 broken links. Run `bash -n scripts/admission-gate.sh`.
- [ ] **Step 3: Run** `make admission-gate` if Docker and kind are available. If they aren't, say so in the PR. Don't claim it passed.
- [ ] **Step 4: Commit** `docs(admission): decisions in the UI, ADR 40 read side, gate asserts the page (SIN-148, PR 4 of 4)`.

### Final gate (after all tasks)

- [ ] `make ci`, `make test-integration`, `make docs`, each actually run, results quoted in the PR.
