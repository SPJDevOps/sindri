//go:build integration

package registry_test

import (
	"errors"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

func TestListPackageRows_YankedVersionDoesNotHeadTheRow(t *testing.T) {
	f := newEvictFixture(t)
	f.hostedRepo("py-hosted", model.ProtocolPyPI)
	for _, v := range []string{"1.0", "2.0", "3.0"} {
		f.publishPyPI("py-hosted", "lib", v)
	}
	latest := func() string {
		t.Helper()
		rows, err := f.reg.ListPackageRows(t.Context(), registry.PackageRowsParams{Repo: "py-hosted", Limit: 10})
		if err != nil || len(rows.Rows) != 1 {
			t.Fatalf("ListPackageRows = %+v, %v", rows, err)
		}
		return rows.Rows[0].Latest
	}
	yank := func(version string) {
		t.Helper()
		if err := f.reg.YankVersion(t.Context(), "py-hosted", "lib", version, "bad", "user:tester"); err != nil {
			t.Fatalf("YankVersion %s: %v", version, err)
		}
	}

	steps := []struct {
		name string
		do   func()
		want string
	}{
		{name: "nothing yanked", do: func() {}, want: "3.0"},
		{name: "the highest is yanked", do: func() { yank("3.0") }, want: "2.0"},
		{name: "a lower one yanked too", do: func() { yank("1.0") }, want: "2.0"},
		{name: "all yanked still names the highest", do: func() { yank("2.0") }, want: "3.0"},
		{name: "un-yanking one brings it back", do: func() {
			if err := f.reg.UnyankVersion(t.Context(), "py-hosted", "lib", "1.0"); err != nil {
				t.Fatalf("UnyankVersion: %v", err)
			}
		}, want: "1.0"},
	}
	for _, s := range steps {
		s.do()
		if got := latest(); got != s.want {
			t.Fatalf("%s: latest = %s, want %s", s.name, got, s.want)
		}
	}
}

func TestYankVersion_IsRefusedOutsideHostedPyPI(t *testing.T) {
	f := newEvictFixture(t)
	f.hostedRepo("npm-hosted", model.ProtocolNPM)
	f.hostedRepo("py-hosted", model.ProtocolPyPI)
	f.publishPyPI("py-hosted", "lib", "1.0")
	if _, err := f.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "py-proxy", Type: model.RepoTypeProxy, Protocol: model.ProtocolPyPI, UpstreamURL: "https://example.com/simple",
	}); err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}

	cases := []struct {
		name, repo, pkg, version string
	}{
		{name: "npm repository", repo: "npm-hosted", pkg: "lib", version: "1.0"},
		{name: "proxy repository", repo: "py-proxy", pkg: "lib", version: "1.0"},
		{name: "unknown repository", repo: "nope", pkg: "lib", version: "1.0"},
		{name: "unknown package", repo: "py-hosted", pkg: "other", version: "1.0"},
		{name: "unknown version", repo: "py-hosted", pkg: "lib", version: "9.9"},
		{name: "empty version", repo: "py-hosted", pkg: "lib", version: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := f.reg.YankVersion(t.Context(), tc.repo, tc.pkg, tc.version, "", "user:tester"); !errors.Is(err, registry.ErrNotFound) {
				t.Errorf("YankVersion = %v, want ErrNotFound", err)
			}
			if err := f.reg.UnyankVersion(t.Context(), tc.repo, tc.pkg, tc.version); !errors.Is(err, registry.ErrNotFound) {
				t.Errorf("UnyankVersion = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestYankVersion_RecordsWhoWhyAndKeepsTheFirstTimestamp(t *testing.T) {
	f := newEvictFixture(t)
	f.hostedRepo("py-hosted", model.ProtocolPyPI)
	f.publishPyPI("py-hosted", "lib", "1.0")

	read := func() (reason, by string, at string) {
		t.Helper()
		if err := f.db.Pool().QueryRow(t.Context(), `SELECT yank_reason, yanked_by, yanked_at::text FROM files WHERE filename = 'lib-1.0.tar.gz'`).Scan(&reason, &by, &at); err != nil {
			t.Fatalf("reading yank columns: %v", err)
		}
		return reason, by, at
	}
	if err := f.reg.YankVersion(t.Context(), "py-hosted", "lib", "1.0", "first", "user:one"); err != nil {
		t.Fatal(err)
	}
	_, _, firstAt := read()
	if err := f.reg.YankVersion(t.Context(), "py-hosted", "lib", "1.0", "second", "user:two"); err != nil {
		t.Fatal(err)
	}
	reason, by, at := read()
	if reason != "second" || by != "user:two" || at != firstAt {
		t.Fatalf("after a re-yank: reason %q by %q at %s; want second, user:two, %s", reason, by, at, firstAt)
	}
}
