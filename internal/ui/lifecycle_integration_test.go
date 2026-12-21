//go:build integration

package ui

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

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
		"Every gate for <span class=\"mono\">dev</span> passes",
		"No lifecycle events recorded.",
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
		"Promotion to prod is blocked.",
		"Requires <span class=\"mono\">sbom</span> evidence, which this artifact does not have",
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
	if !strings.Contains(body, "Every gate for <span class=\"mono\">prod</span> passes") {
		t.Errorf("with the SBOM attached, prod should be unblocked:\n%s", body)
	}
	if strings.Contains(body, "Promotion to prod is blocked") {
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
	if !strings.Contains(alice.body, "No lifecycle events recorded.") {
		t.Errorf("alice's timeline does not say it has no visible events:\n%s", alice.body)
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

	var before int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM evidence`).Scan(&before); err != nil {
		t.Fatal(err)
	}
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
	var after int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM evidence`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("assessing a signature gate recorded evidence: %d rows became %d", before, after)
	}
}
