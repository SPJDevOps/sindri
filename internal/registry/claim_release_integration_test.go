//go:build integration

package registry_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// emptyOut publishes name@1.0.0 to repo and deletes its only file, leaving the
// claim and nothing else (SIN-49).
func (f *npmFixture) emptyOut(repo, name string) {
	f.t.Helper()
	if err := f.publishTo(repo, name, "1.0.0", "latest", name); err != nil {
		f.t.Fatalf("publish %s: %v", name, err)
	}
	if err := f.reg.DeleteFile(f.t.Context(), repo, name, "1.0.0", name+"-1.0.0.tgz", "carol"); err != nil {
		f.t.Fatalf("DeleteFile %s: %v", name, err)
	}
}

func TestReleaseClaim_FreesAnEmptiedNameOrScope(t *testing.T) {
	cases := []struct {
		name         string
		emptied      []string
		release      string
		wantReleased []string
		wantFree     []string // claim lookups that must answer "unclaimed" afterwards
		wantHeld     []string // claim lookups that must still answer "claimed"
	}{
		{
			name: "AnEmptiedScopedName", emptied: []string{"@types/foo"}, release: "@types/foo",
			wantReleased: []string{"@types/foo"}, wantFree: []string{"@types/foo", "@types/other"},
		},
		{
			name: "AnEmptiedUnscopedName", emptied: []string{"left-pad"}, release: "left-pad",
			wantReleased: []string{"left-pad"}, wantFree: []string{"left-pad"},
		},
		{
			name: "TheNameInUppercase", emptied: []string{"@types/foo"}, release: "@Types/Foo",
			wantReleased: []string{"@types/foo"}, wantFree: []string{"@types/foo"},
		},
		{
			name: "AWholeScope", emptied: []string{"@types/foo", "@types/bar", "@kept/x"}, release: "@types",
			wantReleased: []string{"@types/bar", "@types/foo"},
			wantFree:     []string{"@types/foo", "@types/bar", "@types/new"}, wantHeld: []string{"@kept/x"},
		},
		{
			name: "OneNameLeavesTheRestOfItsScopeClaimed", emptied: []string{"@types/foo", "@types/bar"}, release: "@types/foo",
			wantReleased: []string{"@types/foo"}, wantHeld: []string{"@types/bar", "@types/new"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNPMFixture(t)
			for _, n := range tc.emptied {
				f.emptyOut(f.repo, n)
			}

			got, err := f.reg.ReleaseClaim(t.Context(), f.repo, tc.release, "admin", "published by mistake")
			if err != nil {
				t.Fatalf("ReleaseClaim: %v", err)
			}
			if !slices.Equal(got.Released, tc.wantReleased) || got.ReleasedBy != "admin" || got.Reason != "published by mistake" {
				t.Fatalf("ReleaseClaim = %+v, want released %v by admin", got, tc.wantReleased)
			}
			for _, n := range tc.wantFree {
				if f.claimed(f.repo, n) {
					t.Errorf("%s is still claimed after the release", n)
				}
			}
			for _, n := range tc.wantHeld {
				if !f.claimed(f.repo, n) {
					t.Errorf("%s lost its claim, but it was not released", n)
				}
			}
			releases, err := f.reg.ListClaimReleases(t.Context(), f.repo)
			if err != nil || len(releases) != 1 || !slices.Equal(releases[0].Released, tc.wantReleased) {
				t.Fatalf("ListClaimReleases = %+v, %v; want one audit record of %v", releases, err, tc.wantReleased)
			}
		})
	}
}

func TestReleaseClaim_RefusesWhatStillHoldsVersions(t *testing.T) {
	cases := []struct {
		name    string
		release string
	}{
		{name: "ANameWithAVersion", release: "@types/live"},
		{name: "AScopeWithOneLiveName", release: "@types"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newNPMFixture(t)
			f.emptyOut(f.repo, "@types/gone")
			f.mustPublish("@types/live", "1.0.0", "latest", "live")

			_, err := f.reg.ReleaseClaim(t.Context(), f.repo, tc.release, "admin", "")
			if !errors.Is(err, registry.ErrClaimInUse) {
				t.Fatalf("ReleaseClaim = %v, want ErrClaimInUse", err)
			}
			for _, n := range []string{"@types/live", "@types/gone"} {
				if !f.claimed(f.repo, n) {
					t.Errorf("%s lost its claim from a refused release", n)
				}
			}
			if releases, _ := f.reg.ListClaimReleases(t.Context(), f.repo); len(releases) != 0 {
				t.Fatalf("a refused release left an audit record: %+v", releases)
			}
		})
	}
}

func TestReleaseClaim_RefusesWhatIsNotAClaim(t *testing.T) {
	f := newNPMFixture(t)
	f.hostedRepo("oci-hosted", model.ProtocolOCI)
	if _, err := f.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "npm-proxy", Type: model.RepoTypeProxy, Protocol: model.ProtocolNPM, UpstreamURL: "https://upstream.invalid",
	}); err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	f.emptyOut(f.repo, "@types/foo")

	cases := []struct {
		name    string
		repo    string
		release string
		want    error
	}{
		{name: "AnUnknownName", repo: f.repo, release: "nothing", want: registry.ErrNotFound},
		{name: "AnUnknownScope", repo: f.repo, release: "@nothing", want: registry.ErrNotFound},
		{name: "AnUnknownRepository", repo: "missing", release: "@types/foo", want: registry.ErrNotFound},
		{name: "AProxyRepository", repo: "npm-proxy", release: "@types/foo", want: registry.ErrInvalidInput},
		{name: "AnOCIRepository", repo: "oci-hosted", release: "@types/foo", want: registry.ErrInvalidInput},
		{name: "AnEmptyName", repo: f.repo, release: "", want: registry.ErrInvalidInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.reg.ReleaseClaim(t.Context(), tc.repo, tc.release, "admin", ""); !errors.Is(err, tc.want) {
				t.Fatalf("ReleaseClaim = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestReleaseClaim_PyPINamesNormalize(t *testing.T) {
	f := newEvictFixture(t)
	f.hostedRepo("py", model.ProtocolPyPI)
	filename := f.publishPyPI("py", "Our_Lib", "1.0.0")
	if err := f.reg.DeleteFile(t.Context(), "py", "Our_Lib", "1.0.0", filename, "carol"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, err := f.reg.ReleaseClaim(t.Context(), "py", "Our.Lib", "admin", ""); err != nil {
		t.Fatalf("ReleaseClaim: %v", err)
	}
	if f.claimed("py", "our-lib") {
		t.Fatal("our-lib is still claimed after the release")
	}
}
