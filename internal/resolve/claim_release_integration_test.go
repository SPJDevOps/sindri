//go:build integration

package resolve_test

import (
	"net/http"
	"testing"
)

// TestReleaseClaim_ProxyMemberServesTheNameAgain is SIN-56's acceptance case: a
// name published to a hosted member by mistake and then emptied still claims
// its scope, so a virtual answers 404 for all of it. Releasing the claim lets
// the proxy member serve the names the hosted one never had.
func TestReleaseClaim_ProxyMemberServesTheNameAgain(t *testing.T) {
	cases := []struct {
		name    string
		release string
	}{
		{name: "TheNameAlone", release: "@types/foo"},
		{name: "TheWholeScope", release: "@types"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, http.NotFound)
			e.createHostedNPM(t, "internal")
			up := e.createProxyNPM(t, "npmjs", 3600)
			e.publishNPM(t, "internal", "@types/foo", "1.0.0")
			up.offer(t, "@types/node", "public", "20.0.0")
			up.offer(t, "@types/foo", "public", "2.0.0")
			e.createVirtualNPM(t, "all", "internal", "npmjs")

			if err := e.reg.DeleteFile(t.Context(), "internal", "@types/foo", "1.0.0", "foo-1.0.0.tgz", "admin"); err != nil {
				t.Fatalf("DeleteFile: %v", err)
			}
			e.wantNPM(t, "/npm/all/@types%2fnode", http.StatusNotFound)

			if _, err := e.reg.ReleaseClaim(t.Context(), "internal", tc.release, "admin", "published by mistake"); err != nil {
				t.Fatalf("ReleaseClaim: %v", err)
			}

			versions := npmVersionsIn(t, e.wantNPM(t, "/npm/all/@types%2fnode", http.StatusOK))
			if _, ok := versions["20.0.0"]; !ok {
				t.Fatalf("versions = %v, want the proxy's 20.0.0", versions)
			}
		})
	}
}
