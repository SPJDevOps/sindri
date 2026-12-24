//go:build integration

package ui

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

func searchPath(q string) string {
	return "/ui/-/search?" + url.Values{"q": {q}}.Encode()
}

func TestUI_SearchFindsRepositoriesPackagesTagsAndVersions(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "web", "1.0", "search-tag")
	if _, err := e.reg.Publish(t.Context(), registry.PublishParams{
		Repo: "py", Package: "demo", Version: "2.0", Filename: "demo-2.0.tar.gz",
		Body: strings.NewReader("sdist"), Size: int64(len("sdist")),
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	e.publishNPM("npm", "@acme/ui", "1.1.0", "")

	tests := []struct {
		q    string
		want []string
	}{
		{"team-a", []string{`href="/ui/r/team-a"`, "team-a · oci"}},
		{"demo", []string{packageHref("py", "demo"), "py · pypi"}},
		{"acme", []string{packageHref("npm", "@acme/ui"), "npm · npm"}},
		{"web", []string{packageHref("team-a", "web"), "team-a · oci"}},
		{"1.0", []string{`web:1.0`, `/ui/r/team-a/-/artifact?digest=`}},
		{"2.0", []string{`demo 2.0`, packageHref("py", "demo")}},
	}
	for _, tc := range tests {
		t.Run(tc.q, func(t *testing.T) {
			r := e.get("alice", searchPath(tc.q))
			if r.status != http.StatusOK {
				t.Fatalf("GET search %q: %d\n%s", tc.q, r.status, r.body)
			}
			for _, want := range tc.want {
				if !strings.Contains(r.body, want) {
					t.Errorf("search %q lacks %q", tc.q, want)
				}
			}
		})
	}

	// A tag row links to the artifact the tag names, and carries its digest.
	tag := e.get("alice", searchPath("1.0"))
	if !strings.Contains(tag.body, url.Values{"digest": {d.String()}}.Encode()) {
		t.Errorf("tag result does not carry the target digest:\n%s", tag.body)
	}

	// A query with wildcard characters is text, not a pattern.
	for _, q := range []string{"%", "demo%", "%emo"} {
		r := e.get("alice", searchPath(q))
		if r.status != http.StatusOK || !strings.Contains(r.body, "No results for") {
			t.Errorf("search %q: %d, expected no result\n%s", q, r.status, r.body)
		}
	}
}

func TestUI_SearchReferencesResolveToTheirPage(t *testing.T) {
	e := newEnv(t)
	if _, err := e.reg.Publish(t.Context(), registry.PublishParams{
		Repo: "py", Package: "demo", Version: "1.2.3", Filename: "demo-1.2.3.tar.gz",
		Body: strings.NewReader("sdist"), Size: int64(len("sdist")),
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	e.publishNPM("npm", "@acme/ui", "1.2.3", "")
	d := e.push("team-a", "web", "1.0", "search-ref")

	tests := []struct {
		q, want string
	}{
		{"demo==1.2.3", packageHref("py", "demo")},
		{"@acme/ui@1.2.3", packageHref("npm", "@acme/ui")},
		{"team-a/web:1.0", artifactTagHref("team-a", "web", d, "1.0")},
		{"sindri.example.test/team-a/web:1.0", artifactTagHref("team-a", "web", d, "1.0")},
	}
	for _, tc := range tests {
		t.Run(tc.q, func(t *testing.T) {
			r := e.get("alice", searchPath(tc.q))
			if r.status != http.StatusFound {
				t.Fatalf("GET search %q: %d, want 302\n%s", tc.q, r.status, r.body)
			}
			if got := r.header.Get("Location"); got != tc.want {
				t.Errorf("Location = %q, want %q", got, tc.want)
			}
		})
	}

	// The live dropdown gets a row, never a redirect: htmx would follow a 302
	// and swap the target page into the dropdown.
	r := e.get("alice", searchPath("team-a/web:1.0"), "HX-Request", "true")
	if r.status != http.StatusOK || !strings.Contains(r.body, `href="`+artifactTagHref("team-a", "web", d, "1.0")+`"`) {
		t.Fatalf("HX reference search: %d\n%s", r.status, r.body)
	}
	if strings.Contains(r.body, "<!doctype html>") {
		t.Error("HX request rendered a whole page")
	}

	// A reference to a repository the caller may not read resolves to nothing,
	// not to a text search.
	e.push("team-b", "app", "1.0", "secret-ref")
	unreadable := e.get("alice", searchPath("team-b/app:1.0"))
	if unreadable.status != http.StatusOK || !strings.Contains(unreadable.body, "No results for") {
		t.Errorf("unreadable reference: %d\n%s", unreadable.status, unreadable.body)
	}
}

func TestUI_SearchDigestResolvesOrListsReadablePlacements(t *testing.T) {
	e := newEnv(t)
	d := e.push("team-a", "web", "1.0", "digest-search")
	full := d.String()
	prefix := full[:len("sha256:")+8]

	// One readable placement redirects, by full digest and by 8-character prefix.
	for _, q := range []string{full, prefix} {
		r := e.get("alice", searchPath(q))
		if r.status != http.StatusFound || r.header.Get("Location") != artifactHref("team-a", "", d) {
			t.Errorf("GET search %q: %d %q, want redirect to artifact", q, r.status, r.header.Get("Location"))
		}
	}

	// The dropdown shows the artifact link instead of redirecting.
	drop := e.get("alice", searchPath(full), "HX-Request", "true")
	if drop.status != http.StatusOK || !strings.Contains(drop.body, artifactHref("team-a", "", d)) {
		t.Errorf("HX digest search: %d\n%s", drop.status, drop.body)
	}

	// Two readable placements list both repositories instead of choosing one.
	e.addRepos(registry.CreateRepositoryParams{Name: "team-c", Type: model.RepoTypeHosted, Protocol: model.ProtocolOCI,
		Access: model.Access{Read: []string{"team:a"}}})
	e.push("team-c", "web", "1.0", "digest-search")
	listed := e.get("alice", searchPath(full))
	if listed.status != http.StatusOK {
		t.Fatalf("GET search with two placements: %d\n%s", listed.status, listed.body)
	}
	for _, repo := range []string{"team-a", "team-c"} {
		if !strings.Contains(listed.body, repo) {
			t.Errorf("digest placement list lacks %s", repo)
		}
	}
}

func TestUI_SearchUnreadableIsIndistinguishableFromAbsent(t *testing.T) {
	e := newEnv(t)
	e.addRepos(registry.CreateRepositoryParams{Name: "secret", Type: model.RepoTypeHosted, Protocol: model.ProtocolOCI,
		Access: model.Access{Read: []string{"team:b"}}})
	d := e.push("secret", "hidden", "1.0", "unreadable-search")

	// Admin sees the digest and the image name.
	if r := e.get("admin", searchPath(d.String())); r.status != http.StatusFound || r.header.Get("Location") != artifactHref("secret", "", d) {
		t.Errorf("admin digest search: %d %q", r.status, r.header.Get("Location"))
	}
	if r := e.get("admin", searchPath("hidden")); !strings.Contains(r.body, packageHref("secret", "hidden")) {
		t.Errorf("admin name search found nothing:\n%s", r.body)
	}

	digestBefore := e.get("alice", searchPath(d.String()))
	nameBefore := e.get("alice", searchPath("hidden"))
	if digestBefore.status != http.StatusOK || !strings.Contains(digestBefore.body, "No results for") {
		t.Fatalf("alice digest search: %d\n%s", digestBefore.status, digestBefore.body)
	}
	if nameBefore.status != http.StatusOK || !strings.Contains(nameBefore.body, "No results for") {
		t.Fatalf("alice name search: %d\n%s", nameBefore.status, nameBefore.body)
	}
	if strings.Contains(digestBefore.body, "/ui/r/secret") || strings.Contains(nameBefore.body, "/ui/r/secret") {
		t.Error("alice's result names the unreadable repository")
	}

	// Remove the repository: now the artifacts really are absent. The same
	// queries must answer with exactly the same status and bytes as before,
	// so the page cannot confirm that a digest or name exists where the
	// caller cannot read it (invariant I2).
	if err := e.reg.DeleteRepository(t.Context(), "secret"); err != nil {
		t.Fatalf("DeleteRepository: %v", err)
	}
	digestAfter := e.get("alice", searchPath(d.String()))
	nameAfter := e.get("alice", searchPath("hidden"))
	for _, tc := range []struct {
		what          string
		before, after resp
	}{
		{"digest", digestBefore, digestAfter},
		{"name", nameBefore, nameAfter},
	} {
		if tc.before.status != tc.after.status || tc.before.body != tc.after.body {
			t.Errorf("%s response differs between present-but-unreadable and absent: status %d/%d", tc.what, tc.before.status, tc.after.status)
		}
	}
}

func TestUI_SearchCVEIsTheNormalNoResultState(t *testing.T) {
	e := newEnv(t)
	r := e.get("alice", searchPath("CVE-2024-1234"))
	if r.status != http.StatusOK {
		t.Fatalf("GET CVE search: %d\n%s", r.status, r.body)
	}
	for _, want := range []string{"No results for", "CVE-2024-1234", "Results are limited to the repositories you may read."} {
		if !strings.Contains(r.body, want) {
			t.Errorf("CVE search lacks %q:\n%s", want, r.body)
		}
	}
}

func TestUI_SearchDropdownIsBoundedAndHistoryRestoreIsAPage(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 12; i++ {
		name := "pkg-" + string(rune('a'+i))
		if _, err := e.reg.Publish(t.Context(), registry.PublishParams{
			Repo: "py", Package: name, Version: "1.0", Filename: name + "-1.0.tar.gz",
			Body: strings.NewReader(name), Size: int64(len(name)),
		}); err != nil {
			t.Fatalf("Publish %s: %v", name, err)
		}
	}
	drop := e.get("alice", searchPath("pkg-"), "HX-Request", "true")
	if drop.status != http.StatusOK {
		t.Fatalf("HX search: %d\n%s", drop.status, drop.body)
	}
	if strings.Contains(drop.body, "<!doctype html>") || !strings.Contains(drop.body, `class="search-menu"`) {
		t.Errorf("HX search is not the dropdown partial:\n%s", drop.body)
	}
	if n := strings.Count(drop.body, "<li><a href="); n == 0 || n > searchDropdownRows {
		t.Errorf("dropdown has %d rows, want 1..%d", n, searchDropdownRows)
	}
	empty := e.get("alice", searchPath("zzz-none"), "HX-Request", "true")
	if empty.status != http.StatusOK || !strings.Contains(empty.body, `class="search-empty"`) {
		t.Errorf("HX no-result: %d\n%s", empty.status, empty.body)
	}
	restore := e.get("alice", searchPath("pkg-"), "HX-Request", "true", "HX-History-Restore-Request", "true")
	if restore.status != http.StatusOK || !strings.Contains(restore.body, "<!doctype html>") {
		t.Errorf("history restore did not render a full page: %d", restore.status)
	}
}

func TestUI_HeaderHasSearchForm(t *testing.T) {
	e := newEnv(t)
	r := e.get("alice", "/ui/")
	if r.status != http.StatusOK {
		t.Fatalf("GET /ui/: %d", r.status)
	}
	for _, want := range []string{
		`<form class="search" method="get" action="/ui/-/search"`,
		`id="search-q" name="q"`,
		`hx-get="/ui/-/search" hx-target="#search-results"`,
		`id="search-results"`,
	} {
		if !strings.Contains(r.body, want) {
			t.Errorf("header lacks %q", want)
		}
	}
}
