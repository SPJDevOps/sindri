//go:build integration

package ui

import (
	"net/http"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/lifecycle"
	"github.com/spj/sindri/internal/model"
)

// TestUI_EnvironmentsPageShowsStagesGatesAndChanges proves the environments
// page answers, without the API, the two questions SIN-102 names: what is
// approved for a stage, and what changed there lately.
func TestUI_EnvironmentsPageShowsStagesGatesAndChanges(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "app", "1.0", "environments-page")
	if _, err := e.lc.SetStages(t.Context(), []lifecycle.StageSpec{
		{Name: "dev"},
		{Name: "stage", Gates: []lifecycle.GateRule{{Evidence: model.EvidenceSBOM}}},
		{Name: "prod", Gates: []lifecycle.GateRule{{Evidence: model.EvidenceSBOM}}},
	}); err != nil {
		t.Fatalf("SetStages: %v", err)
	}
	e.promote(t, d, "team-a", "dev")

	r := e.get("alice", "/ui/-/environments")
	if r.status != http.StatusOK {
		t.Fatalf("GET /ui/-/environments: %d\n%s", r.status, r.body)
	}
	for _, want := range []string{
		`<h1 class="page-title">Environments</h1>`,
		`<h2 id="stage-dev" class="section-title">dev</h2>`,
		`<h2 id="stage-stage" class="section-title">stage</h2>`,
		`<h2 id="stage-prod" class="section-title">prod</h2>`,
		"needs: sbom",        // the stage gate, in plain words from configuration
		`1 artifacts currently approved`,
		`<span class="dot ok" aria-hidden="true"></span>approve`,
		"user:admin", // who approved
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("the environments page lacks %q:\n%s", want, r.body)
		}
	}

	// A revocation is shown struck through in the recent changes list, never
	// silently missing.
	if _, err := e.lc.Revoke(t.Context(), lifecycle.ChangeParams{
		Digest: d, Repository: "team-a", Stage: "dev", Actor: "user:admin", Reason: "bad build",
	}); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	r = e.get("alice", "/ui/-/environments")
	if r.status != http.StatusOK {
		t.Fatalf("GET after revoke: %d\n%s", r.status, r.body)
	}
	if !strings.Contains(r.body, `class="revoked"`) || !strings.Contains(r.body, "revoke") {
		t.Errorf("the revocation is not struck through in the changes list:\n%s", r.body)
	}
}

// TestUI_EnvironmentsPageShowsOnlyReadableRepositories proves the page scopes
// every stage to the repositories the caller may read: a promotion in team-b
// never appears to a reader of team-a, and an administrator sees it.
func TestUI_EnvironmentsPageShowsOnlyReadableRepositories(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-b", "app", "1.0", "environments-scoping")
	e.promote(t, d, "team-b", "dev")

	alice := e.get("alice", "/ui/-/environments")
	if alice.status != http.StatusOK {
		t.Fatalf("alice GET: %d\n%s", alice.status, alice.body)
	}
	if strings.Contains(alice.body, "team-b") {
		t.Errorf("alice sees a team-b promotion:\n%s", alice.body)
	}

	admin := e.get("admin", "/ui/-/environments")
	if admin.status != http.StatusOK {
		t.Fatalf("admin GET: %d\n%s", admin.status, admin.body)
	}
	if !strings.Contains(admin.body, "team-b") {
		t.Errorf("the admin does not see the team-b promotion:\n%s", admin.body)
	}
}
