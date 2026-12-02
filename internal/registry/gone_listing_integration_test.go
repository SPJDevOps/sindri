//go:build integration

package registry_test

import (
	"slices"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// TestListings_HideAProxyFileUpstreamNoLongerLists is SIN-65's listing decision
// (ADR 24): a cached file flagged upstream_gone_at already answers 404 when
// fetched, so no listing shows it, and a version or package whose every file is
// flagged is not shown either. Relisting brings it back.
func TestListings_HideAProxyFileUpstreamNoLongerLists(t *testing.T) {
	cases := []struct {
		name     string
		protocol model.Protocol
		pkg      string
		files    map[string]string // version to filename
	}{
		{name: "PyPI", protocol: model.ProtocolPyPI, pkg: "demo", files: map[string]string{
			"1.0": "demo-1.0-py3-none-any.whl", "2.0": "demo-2.0-py3-none-any.whl"}},
		{name: "npm", protocol: model.ProtocolNPM, pkg: "@acme/ui", files: map[string]string{
			"1.0.0": "ui-1.0.0.tgz", "2.0.0": "ui-2.0.0.tgz"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvictFixture(t)
			ctx := t.Context()
			f.proxy("proxy", tc.protocol, 60, 0)
			for version, filename := range tc.files {
				f.place("proxy", tc.pkg, version, filename)
			}
			versions := func() []string {
				t.Helper()
				page, err := f.reg.ListVersions(ctx, registry.ListVersionsParams{Repo: "proxy", Package: tc.pkg})
				if err != nil {
					return nil
				}
				var out []string
				for _, v := range page.Items {
					out = append(out, v.Version)
				}
				return out
			}
			rowVersions := func() int64 {
				t.Helper()
				rows, err := f.reg.ListPackageRows(ctx, registry.PackageRowsParams{Repo: "proxy"})
				if err != nil {
					t.Fatalf("ListPackageRows: %v", err)
				}
				if len(rows.Rows) == 0 {
					return 0
				}
				return rows.Rows[0].Versions
			}
			if got := versions(); len(got) != 2 || rowVersions() != 2 || len(f.listed("proxy")) != 1 {
				t.Fatalf("before the flag: versions %v, rows %d, packages %v", got, rowVersions(), f.listed("proxy"))
			}

			// Upstream lists only the newer file.
			keep := tc.files[latestOf(tc.files)]
			if err := f.reg.SyncProxyFiles(ctx, "proxy", tc.pkg, []string{keep}); err != nil {
				t.Fatalf("SyncProxyFiles: %v", err)
			}
			if got := versions(); !slices.Equal(got, []string{latestOf(tc.files)}) {
				t.Fatalf("ListVersions = %v, want the flagged version hidden", got)
			}
			if n := rowVersions(); n != 1 {
				t.Fatalf("ListPackageRows counts %d versions, want 1", n)
			}
			if tc.protocol == model.ProtocolNPM {
				pkg, err := f.reg.GetNPMPackage(ctx, "proxy", tc.pkg)
				if err != nil || len(pkg.Versions) != 1 || pkg.Versions[0].Version != latestOf(tc.files) {
					t.Fatalf("GetNPMPackage = %+v, %v; want only %s", pkg.Versions, err, latestOf(tc.files))
				}
			} else {
				files, err := f.reg.ListPackageFiles(ctx, "proxy", tc.pkg)
				if err != nil || len(files) != 1 || files[0].Filename != keep {
					t.Fatalf("ListPackageFiles = %+v, %v; want only %s", files, err, keep)
				}
			}

			// Upstream drops the rest: nothing is left to show, so the package goes too.
			if err := f.reg.SyncProxyFiles(ctx, "proxy", tc.pkg, nil); err != nil {
				t.Fatalf("SyncProxyFiles: %v", err)
			}
			if got := versions(); len(got) != 0 {
				t.Fatalf("ListVersions = %v, want nothing", got)
			}
			if got := f.listed("proxy"); len(got) != 0 {
				t.Fatalf("ListPackages = %v, want a package of flagged files hidden", got)
			}
			if rows, err := f.reg.ListPackageRows(ctx, registry.PackageRowsParams{Repo: "proxy"}); err != nil || len(rows.Rows) != 0 {
				t.Fatalf("ListPackageRows = %+v, %v; want no rows", rows.Rows, err)
			}

			// Relisting shows it again.
			if err := f.reg.SyncProxyFiles(ctx, "proxy", tc.pkg, []string{keep}); err != nil {
				t.Fatalf("SyncProxyFiles: %v", err)
			}
			if got := versions(); !slices.Equal(got, []string{latestOf(tc.files)}) {
				t.Fatalf("ListVersions after relisting = %v", got)
			}
		})
	}
}

func latestOf(files map[string]string) string {
	var versions []string
	for v := range files {
		versions = append(versions, v)
	}
	slices.Sort(versions)
	return versions[len(versions)-1]
}
