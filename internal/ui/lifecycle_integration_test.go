//go:build integration

package ui

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/sigverify"
)

func TestUI_ArtifactTimelineAndNextStageBlockers(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "timeline-next-stage")
	if _, err := e.lc.SetStages(t.Context(), []lifecycle.StageSpec{
		{Name: "dev"},
		{Name: "prod", Gates: []lifecycle.GateRule{{Evidence: model.EvidenceSBOM}}},
	}); err != nil {
		t.Fatalf("SetStages: %v", err)
	}
	path := artifactPath("team-a", "app", d, "")
	page := func() string {
		t.Helper()
		r := e.get("alice", path)
		if r.status != http.StatusOK {
			t.Fatalf("GET %s: %d\n%s", path, r.status, r.body)
		}
		return r.body
	}
	countEvidence := func() int {
		t.Helper()
		var n int
		if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM evidence`).Scan(&n); err != nil {
			t.Fatalf("counting evidence: %v", err)
		}
		return n
	}

	body := page()
	for _, want := range []string{
		`<h2 class="section-title">Lifecycle</h2>`,
		`<ol class="stage-rail"`,
		`<li><span class="mono">dev</span> <span class="pill none">not yet</span></li>`,
		`<li><span class="mono">prod</span> <span class="pill none">not yet</span></li>`,
		"Every gate for <span class=\"mono\">dev</span> passes",
		`<span class="pill">published</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("a fresh artifact page lacks %q:\n%s", want, body)
		}
	}

	beforeEvidence := countEvidence()
	e.promote(t, d, "team-a", "dev")
	body = page()
	for _, want := range []string{
		`<span class="pill approve">approved</span> <span class="mono">dev</span> in <a class="mono" href="/ui/r/team-a">team-a</a> by <span class="mono">user:admin</span>`,
		"use test",
		`<li><span class="mono">dev</span> <span class="pill approve">approved</span></li>`,
		`<div class="callout fail"><strong>Blocked for prod: sbom evidence is required</strong></div>`,
		`<span class="pill fail">fail</span> <span class="mono">sbom</span>`,
		"evidence is missing",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the artifact page lacks %q:\n%s", want, body)
		}
	}
	if got := countEvidence(); got != beforeEvidence {
		t.Errorf("viewing the lifecycle blocks wrote evidence: %d rows became %d", beforeEvidence, got)
	}

	if _, err := e.ev.Attach(t.Context(), evidence.AttachParams{
		Subject: d, Type: model.EvidenceSBOM, MediaType: "application/spdx+json",
		Body: strings.NewReader(`{"spdxVersion":"SPDX-2.3"}`), Size: -1, Actor: "user:alice",
	}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	body = page()
	if !strings.Contains(body, `<span class="pill">evidence attached</span>`) || !strings.Contains(body, "sbom application/spdx+json") {
		t.Errorf("the timeline does not show the attached SBOM:\n%s", body)
	}
	if !strings.Contains(body, "Every gate for <span class=\"mono\">prod</span> passes") {
		t.Errorf("with the SBOM attached, prod should be unblocked:\n%s", body)
	}
	if strings.Contains(body, "Blocked for prod") {
		t.Errorf("the page still blocks prod after the gate is met:\n%s", body)
	}

	e.promote(t, d, "team-a", "prod")
	body = page()
	if !strings.Contains(body, "No next stage: this artifact is approved at every stage this repository allows.") {
		t.Errorf("after promoting to prod, the page should name no next stage:\n%s", body)
	}
	prodEvent := `<span class="pill approve">approved</span> <span class="mono">prod</span> in <a class="mono" href="/ui/r/team-a">team-a</a>`
	devEvent := `<span class="pill approve">approved</span> <span class="mono">dev</span> in <a class="mono" href="/ui/r/team-a">team-a</a>`
	if !strings.Contains(body, prodEvent) || !strings.Contains(body, devEvent) {
		t.Errorf("the timeline lost events after the second promotion:\n%s", body)
	} else if strings.Index(body, prodEvent) > strings.Index(body, devEvent) {
		t.Errorf("the timeline lists the older dev event before the newer prod event:\n%s", body)
	}
	if !strings.Contains(body, `<li><span class="mono">prod</span> <span class="pill approve">approved</span></li>`) {
		t.Errorf("the stage rail does not show prod approved:\n%s", body)
	}

	if _, err := e.lc.Revoke(t.Context(), lifecycle.ChangeParams{
		Digest: d, Repository: "team-a", Stage: "prod", Actor: "user:admin", Reason: "bad",
	}); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	body = page()
	if !strings.Contains(body, `<span class="pill revoke">revoked</span> <span class="mono">prod</span> in <a class="mono" href="/ui/r/team-a">team-a</a> by <span class="mono">user:admin</span>`) {
		t.Errorf("the timeline does not show the revocation:\n%s", body)
	}
	if !strings.Contains(body, `<li><span class="mono">prod</span> <span class="pill revoke">revoked</span></li>`) {
		t.Errorf("the stage rail does not show prod revoked:\n%s", body)
	}
}

// The timeline reads the lifecycle ledger, which is not scoped by repository:
// the page must filter it to repositories the caller may read, exactly as it
// filters the state table.
func TestUI_ArtifactTimelineNeverNamesAnUnreadableRepository(t *testing.T) {
	e := newEnv(t)
	a := e.push("team-a", "app", "1.0", "shared-timeline")
	b := e.push("team-b", "app", "1.0", "shared-timeline")
	if a != b {
		t.Fatalf("the same manifest has two digests: %s and %s", a, b)
	}
	e.promote(t, a, "team-b", "dev")
	path := artifactPath("team-a", "app", a, "")

	alice := e.get("alice", path)
	if alice.status != http.StatusOK {
		t.Fatalf("alice GET: %d\n%s", alice.status, alice.body)
	}
	if strings.Contains(alice.body, "team-b") || strings.Contains(alice.body, "user:admin") {
		t.Errorf("alice sees a lifecycle event from team-b:\n%s", alice.body)
	}
	if strings.Contains(alice.body, `<span class="pill approve">approved</span>`) {
		t.Errorf("alice sees team-b's approval:\n%s", alice.body)
	}
	if !strings.Contains(alice.body, `<span class="pill">published</span>`) {
		t.Errorf("alice's timeline does not show the subject's publish:\n%s", alice.body)
	}
	if !strings.Contains(alice.body, "Every gate for <span class=\"mono\">dev</span> passes") {
		t.Errorf("a team-b promotion changed team-a's next stage:\n%s", alice.body)
	}

	admin := e.get("admin", path)
	if admin.status != http.StatusOK {
		t.Fatalf("admin GET: %d\n%s", admin.status, admin.body)
	}
	if !strings.Contains(admin.body, `<span class="pill approve">approved</span> <span class="mono">dev</span> in <a class="mono" href="/ui/r/team-b">team-b</a>`) {
		t.Errorf("admin does not see the visible team-b event:\n%s", admin.body)
	}
}

// spyVerifier accepts every signature policy and counts calls. It lets the test
// prove that assessing a signature gate on a page view verifies without
// recording the signature evidence a promotion would write.
type spyVerifier struct {
	calls   atomic.Int64
	subject model.Digest
}

func (v *spyVerifier) Verify(_ context.Context, _ uuid.UUID, subject model.Digest, _ sigverify.Policy) (sigverify.Result, error) {
	v.calls.Add(1)
	v.subject = subject
	return sigverify.Result{Referrer: subject, Bundle: subject}, nil
}

func TestUI_ArtifactNextStageSignatureCheckWritesNoEvidence(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "readonly-signature")
	if _, err := e.lc.SetStages(t.Context(), []lifecycle.StageSpec{
		{Name: "dev"},
		{Name: "prod", Gates: []lifecycle.GateRule{{Signature: &lifecycle.SignatureRule{
			Identities: []lifecycle.SignatureIdentity{{Issuer: "https://issuer.example", Subject: "alice@example.com"}},
		}}}},
	}); err != nil {
		t.Fatalf("SetStages: %v", err)
	}
	e.promote(t, d, "team-a", "dev")
	spy := &spyVerifier{}
	e.lc.SetSignatureVerifier(spy)

	before := countActivity(t, e)
	r := e.get("alice", artifactPath("team-a", "app", d, ""))
	if r.status != http.StatusOK {
		t.Fatalf("GET: %d\n%s", r.status, r.body)
	}
	if spy.calls.Load() != 1 {
		t.Errorf("signature verifier called %d times, want 1", spy.calls.Load())
	}
	if spy.subject != d {
		t.Errorf("verifier saw subject %s, want %s", spy.subject, d)
	}
	if !strings.Contains(r.body, "Every gate for <span class=\"mono\">prod</span> passes") {
		t.Errorf("a verified signature did not unblock prod:\n%s", r.body)
	}
	if after := countActivity(t, e); after != before {
		t.Errorf("assessing a signature gate wrote state: %+v became %+v", before, after)
	}
}

// errorVerifier fails like an unavailable object store, which is not a signature
// refusal. On the read-only assessment path that must be a failing gate, not a
// 500 hiding the artifact.
type errorVerifier struct{ err error }

func (v errorVerifier) Verify(context.Context, uuid.UUID, model.Digest, sigverify.Policy) (sigverify.Result, error) {
	return sigverify.Result{}, v.err
}

func TestUI_ArtifactSignatureVerifierFailureIsAFailingGate(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "readonly-signature-error")
	if _, err := e.lc.SetStages(t.Context(), []lifecycle.StageSpec{
		{Name: "dev"},
		{Name: "prod", Gates: []lifecycle.GateRule{{Signature: &lifecycle.SignatureRule{
			Identities: []lifecycle.SignatureIdentity{{Issuer: "https://issuer.example", Subject: "alice@example.com"}},
		}}}},
	}); err != nil {
		t.Fatalf("SetStages: %v", err)
	}
	e.promote(t, d, "team-a", "dev")
	e.lc.SetSignatureVerifier(errorVerifier{err: errors.New("bundle store unavailable")})

	r := e.get("alice", artifactPath("team-a", "app", d, ""))
	if r.status != http.StatusOK {
		t.Fatalf("GET: %d\n%s", r.status, r.body)
	}
	for _, want := range []string{
		"Blocked for prod: signature verification could not be completed on this server",
		`<span class="pill fail">fail</span> <span class="mono">signature(alice@example.com via https://issuer.example)</span>`,
		"signature verification could not be completed on this server",
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("the page lacks %q:\n%s", want, r.body)
		}
	}
}

func TestUI_ArtifactRefusalNamesGateAndCVEWithoutAPI(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "refusal-cve")
	if _, err := e.lc.SetStages(t.Context(), []lifecycle.StageSpec{
		{Name: "dev"},
		{Name: "prod", Gates: []lifecycle.GateRule{{Scan: &lifecycle.ScanRule{MaxSeverity: lifecycle.SeverityHigh}}}},
	}); err != nil {
		t.Fatalf("SetStages: %v", err)
	}
	e.promote(t, d, "team-a", "dev")
	now := time.Now()
	insertEvidence(t, e, d, "scan", "application/vnd.aquasec.trivy.report+json", `{
		"producer":"sindri","platform":"linux/amd64","platforms":["linux/amd64"],
		"vulnerabilities":[],"severity_counts":{}
	}`, "system:scanner", now.Add(-2*time.Minute))
	insertEvidence(t, e, d, "scan", "application/vnd.aquasec.trivy.report+json", `{
		"producer":"sindri","platform":"linux/amd64","platforms":["linux/amd64"],
		"vulnerabilities":[{"id":"CVE-2026-1234","severity":"CRITICAL","package":"openssl","installed":"1.1.1"}],
		"severity_counts":{"CRITICAL":1},
		"new_vulnerabilities":["CVE-2026-1234"]
	}`, "system:scanner", now.Add(-time.Minute))

	r := e.get("alice", artifactPath("team-a", "app", d, ""))
	if r.status != http.StatusOK {
		t.Fatalf("GET: %d\n%s", r.status, r.body)
	}
	for _, want := range []string{
		"Blocked for prod: CVE-2026-1234 is CRITICAL and the ceiling is high",
		`<div class="callout fail">`,
		`<span class="pill fail">fail</span> <span class="mono">scan.max_severity=high</span>`,
		"linux/amd64: findings above the ceiling: CVE-2026-1234 CRITICAL",
		`<span class="pill">scanned</span>`,
		`<span class="pill">re-scanned</span>`,
		"new findings: CVE-2026-1234",
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("the refusal page lacks %q:\n%s", want, r.body)
		}
	}
}

func TestUI_ArtifactBlockedNextStageHidesPromoteCommand(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "blocked-promote")
	if _, err := e.lc.SetStages(t.Context(), []lifecycle.StageSpec{
		{Name: "dev"},
		{Name: "prod", Gates: []lifecycle.GateRule{{Evidence: model.EvidenceSBOM}}},
	}); err != nil {
		t.Fatalf("SetStages: %v", err)
	}
	e.promote(t, d, "team-a", "dev")
	path := artifactPath("team-a", "app", d, "")

	blocked := e.get("admin", path)
	if blocked.status != http.StatusOK {
		t.Fatalf("GET: %d\n%s", blocked.status, blocked.body)
	}
	if !strings.Contains(blocked.body, "Blocked for prod: sbom evidence is required") {
		t.Errorf("the page does not name the blocked gate:\n%s", blocked.body)
	}
	if strings.Contains(blocked.body, "/promote") {
		t.Errorf("a blocked next stage still offers a promote command:\n%s", blocked.body)
	}
	if !strings.Contains(blocked.body, "/revoke") {
		t.Errorf("a writer lost the revoke command:\n%s", blocked.body)
	}

	if _, err := e.ev.Attach(t.Context(), evidence.AttachParams{
		Subject: d, Type: model.EvidenceSBOM, MediaType: "application/spdx+json",
		Body: strings.NewReader(`{"spdxVersion":"SPDX-2.3"}`), Size: -1, Actor: "user:alice",
	}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	ready := e.get("admin", path)
	if ready.status != http.StatusOK {
		t.Fatalf("GET: %d\n%s", ready.status, ready.body)
	}
	if !strings.Contains(ready.body, "Every gate for <span class=\"mono\">prod</span> passes") {
		t.Errorf("the unblocked next stage is not named:\n%s", ready.body)
	}
	if !strings.Contains(ready.body, "/promote") || !strings.Contains(ready.body, `{"repository":"team-a","stage":"prod","reason":"from the web interface"}`) {
		t.Errorf("the ready next stage does not offer the promote command:\n%s", ready.body)
	}
}

func TestUI_ArtifactPageViewLeavesLedgerDecisionsAndEvidenceUntouched(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "page-view-readonly")
	if _, err := e.lc.SetStages(t.Context(), []lifecycle.StageSpec{
		{Name: "dev"},
		{Name: "prod", Gates: []lifecycle.GateRule{{Evidence: model.EvidenceSBOM}}},
	}); err != nil {
		t.Fatalf("SetStages: %v", err)
	}
	e.promote(t, d, "team-a", "dev")
	e.sindriScan(d, "", map[string]int{"LOW": 1})

	before := countActivity(t, e)
	if before.Ledger == 0 || before.Evidence == 0 {
		t.Fatalf("the setup wrote no history to prove the page leaves alone: %+v", before)
	}
	r := e.get("admin", artifactPath("team-a", "app", d, ""))
	if r.status != http.StatusOK {
		t.Fatalf("GET: %d\n%s", r.status, r.body)
	}
	for _, want := range []string{
		`<span class="pill">published</span>`,
		`<span class="pill">scanned</span>`,
		`<span class="pill approve">approved</span>`,
		"Blocked for prod: sbom evidence is required",
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("the page lacks %q:\n%s", want, r.body)
		}
	}
	partial := e.get("alice", "/ui/r/team-a/-/timeline?digest="+d.String(), "HX-Request", "true")
	if partial.status != http.StatusOK {
		t.Fatalf("timeline partial GET: %d\n%s", partial.status, partial.body)
	}
	if after := countActivity(t, e); after != before {
		t.Errorf("a page view wrote state: %+v became %+v", before, after)
	}
}

func TestUI_ArtifactTimelinePagesAtTwentyAndLoadsMore(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "timeline-paging")
	e.promote(t, d, "team-a", "dev")
	if _, err := e.pool.Exec(t.Context(), `
		INSERT INTO evidence (subject_digest, type, media_type, blob_digest, metadata, created_by, created_at)
		SELECT $1, 'sbom', 'application/spdx+json', $1, '{}'::jsonb, 'token:ci', now() - (g * interval '1 minute')
		FROM generate_series(1, 21) g`, d.String()); err != nil {
		t.Fatalf("inserting evidence: %v", err)
	}
	// The timeline holds the publish, 21 attachments, and one approval: 23.
	page := e.get("alice", artifactPath("team-a", "app", d, ""))
	if page.status != http.StatusOK {
		t.Fatalf("GET: %d\n%s", page.status, page.body)
	}
	if got := timelineRowCount(t, page.body); got != 20 {
		t.Errorf("the first page shows %d timeline entries, want 20", got)
	}
	moreRe := regexp.MustCompile(`data-more="timeline" hx-get="([^"]+)"`)
	m := moreRe.FindStringSubmatch(page.body)
	if len(m) != 2 {
		t.Fatalf("the first page has no load-more button:\n%s", page.body)
	}
	moreURL := m[1]
	if !strings.Contains(moreURL, "/ui/r/team-a/-/timeline?") || !strings.Contains(moreURL, "before=") {
		t.Errorf("load-more address = %q", moreURL)
	}

	plain := e.get("alice", moreURL)
	if plain.status != http.StatusFound {
		t.Errorf("a plain GET of the partial answered %d, want a redirect", plain.status)
	}
	next := e.get("alice", moreURL, "HX-Request", "true")
	if next.status != http.StatusOK {
		t.Fatalf("load more: %d\n%s", next.status, next.body)
	}
	if strings.Contains(next.body, "<html") {
		t.Errorf("the partial returned a whole page:\n%s", next.body)
	}
	if got := strings.Count(next.body, `<div class="row">`); got != 3 {
		t.Errorf("the second page shows %d rows, want the remaining 3:\n%s", got, next.body)
	}
	if strings.Contains(next.body, `data-more="timeline"`) {
		t.Errorf("the last page still offers load more:\n%s", next.body)
	}
}

type activityCounts struct {
	Ledger    int
	Decisions int
	Evidence  int
}

func countActivity(t *testing.T, e *env) activityCounts {
	t.Helper()
	var c activityCounts
	if err := e.pool.QueryRow(t.Context(), `
		SELECT (SELECT count(*) FROM lifecycle_events),
		       (SELECT count(*) FROM admission_decisions),
		       (SELECT count(*) FROM evidence)`).Scan(&c.Ledger, &c.Decisions, &c.Evidence); err != nil {
		t.Fatalf("counting stored state: %v", err)
	}
	return c
}

func insertEvidence(t *testing.T, e *env, d model.Digest, evType, mediaType, metadata, createdBy string, at time.Time) {
	t.Helper()
	if _, err := e.pool.Exec(t.Context(), `
		INSERT INTO evidence (subject_digest, type, media_type, blob_digest, metadata, created_by, created_at)
		VALUES ($1, $2, $3, $1, $4::jsonb, $5, $6)`,
		d.String(), evType, mediaType, metadata, createdBy, at); err != nil {
		t.Fatalf("inserting evidence: %v", err)
	}
}

func timelineRowCount(t *testing.T, body string) int {
	t.Helper()
	start := strings.Index(body, `<div class="rows" id="timeline">`)
	if start < 0 {
		t.Fatalf("the page has no timeline:\n%s", body)
	}
	rest := body[start:]
	end := strings.Index(rest, `</section>`)
	if end < 0 {
		end = len(rest)
	}
	return strings.Count(rest[:end], `<div class="row">`)
}
