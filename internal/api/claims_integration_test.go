//go:build integration

package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

func TestAPI_ReleaseClaim(t *testing.T) {
	e := newAuditEnv(t)
	const repo = "npm-hosted"
	if _, err := e.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: repo, Type: model.RepoTypeHosted, Protocol: model.ProtocolNPM,
	}); err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	pkgs := "/api/v1/repositories/" + repo + "/packages/"
	claims := "/api/v1/repositories/" + repo + "/claims/"
	emptyOut := func(escaped, filename string) {
		t.Helper()
		if status, body := e.do(t, "admin", http.MethodDelete, pkgs+escaped+"/versions/1.0.0/files/"+filename); status != http.StatusNoContent {
			t.Fatalf("delete %s = %d %s", escaped, status, body)
		}
	}
	publishNPM(t, e, repo, "@types/gone", "gone-1.0.0.tgz", "1.0.0", "latest")
	publishNPM(t, e, repo, "@types/live", "live-1.0.0.tgz", "1.0.0", "latest")
	publishNPM(t, e, repo, "@acme/ui", "ui-1.0.0.tgz", "1.0.0", "latest")
	emptyOut("@types%2Fgone", "gone-1.0.0.tgz")
	emptyOut("@acme%2Fui", "ui-1.0.0.tgz")

	cases := []struct {
		name       string
		token      string
		path       string
		wantStatus int
		wantBody   string
	}{
		{name: "ANonAdminIsRefused", token: "alice", path: "@acme%2Fui", wantStatus: http.StatusForbidden},
		{name: "ANameWithVersionsIsRefused", token: "admin", path: "@types%2Flive", wantStatus: http.StatusConflict, wantBody: "CLAIM_IN_USE"},
		{name: "AScopeWithAVersionIsRefused", token: "admin", path: "@types", wantStatus: http.StatusConflict, wantBody: "CLAIM_IN_USE"},
		{name: "AnUnknownClaimIs404", token: "admin", path: "@nothing%2Fhere", wantStatus: http.StatusNotFound},
		{name: "AnEmptiedNameIsReleased", token: "admin", path: "@acme%2Fui", wantStatus: http.StatusOK, wantBody: `"released":["@acme/ui"]`},
		{name: "ReleasingTwiceIs404", token: "admin", path: "@acme%2Fui", wantStatus: http.StatusNotFound},
		{name: "AnEmptiedScopeMemberIsReleased", token: "admin", path: "@types%2Fgone", wantStatus: http.StatusOK, wantBody: `"released_by"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := e.do(t, tc.token, http.MethodDelete, claims+tc.path)
			if status != tc.wantStatus || !strings.Contains(body, tc.wantBody) {
				t.Fatalf("DELETE %s as %s = %d %s, want %d containing %q", tc.path, tc.token, status, body, tc.wantStatus, tc.wantBody)
			}
		})
	}
}
