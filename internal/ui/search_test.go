package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

func TestParseSearch_ClassifiesWhatWasPasted(t *testing.T) {
	full := "sha256:" + strings.Repeat("a", 64)
	tests := map[string]struct {
		kind     searchKind
		protocol model.Protocol
	}{
		"web":                   {searchText, ""},
		full:                    {searchDigest, ""},
		full[:len("sha256:")+8]: {searchDigest, ""},
		full[:len("sha256:")+7]: {searchText, ""},
		"CVE-2024-1234":         {searchCVE, ""},
		"cve-2024-1234":         {searchCVE, ""},
		"CVE-2024-123":          {searchText, ""},
		"demo==1.2.3":           {searchReference, model.ProtocolPyPI},
		"@acme/ui@1.2.3":        {searchReference, model.ProtocolNPM},
		"ui@1.2.3":              {searchReference, model.ProtocolNPM},
		"ghcr.io/team/app:v1":   {searchReference, model.ProtocolOCI},
		"team/app:v1":           {searchReference, model.ProtocolOCI},
		"foo:bar":               {searchText, ""},
	}
	for in, want := range tests {
		got := parseSearch(in)
		if got.Kind != want.kind || got.Protocol != want.protocol {
			t.Errorf("parseSearch(%q) = kind %v protocol %q, want kind %v protocol %q", in, got.Kind, got.Protocol, want.kind, want.protocol)
		}
	}
	// A PyPI and an npm reference carry the name and version split apart.
	if got := parseSearch("demo==1.2.3"); got.Name != "demo" || got.Version != "1.2.3" {
		t.Errorf("PyPI reference = %q==%q", got.Name, got.Version)
	}
	if got := parseSearch("@acme/ui@1.2.3"); got.Name != "@acme/ui" || got.Version != "1.2.3" {
		t.Errorf("npm reference = %q@%q", got.Name, got.Version)
	}
}

func TestParseOCIReference_MatchesTheLongestReadableRepository(t *testing.T) {
	repos := []string{"team", "team/app", "apps"}
	tests := []struct {
		in        string
		repo, img string
		tag       string
		ok        bool
	}{
		{"team/app/web:1.0", "team/app", "web", "1.0", true},
		{"team/web:1.0", "team", "web", "1.0", true},
		{"ghcr.io/team/app/web:1.0", "team/app", "web", "1.0", true},
		{"localhost:5000/team/app:1.0", "team/app", registry.OCIRootPackage, "1.0", true},
		{"other/team/app/web:1.0", "", "", "", false},
		{"team/web", "", "", "", false},
	}
	for _, tc := range tests {
		repo, img, tag, ok := parseOCIReference(tc.in, repos)
		if ok != tc.ok || repo != tc.repo || img != tc.img || tag != tc.tag {
			t.Errorf("parseOCIReference(%q) = %q %q %q %v, want %q %q %q %v", tc.in, repo, img, tag, ok, tc.repo, tc.img, tc.tag, tc.ok)
		}
	}
	// A repository the caller may not read is not in the readable set, so its
	// reference does not resolve at all.
	if _, _, _, ok := parseOCIReference("team-b/app:v1", []string{"team/app"}); ok {
		t.Error("an unreadable repository resolved")
	}
}

func TestMatchRepos_PrefixBeforeSubstring(t *testing.T) {
	repos := []model.Repository{
		{Name: "x/web", Protocol: model.ProtocolOCI},
		{Name: "web", Protocol: model.ProtocolPyPI},
		{Name: "web-tools", Protocol: model.ProtocolNPM},
	}
	rows := matchRepos(repos, "web", 2)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if rows[0].Label != "web" || rows[1].Label != "web-tools" {
		t.Errorf("order = %q, %q; want prefix matches first", rows[0].Label, rows[1].Label)
	}
}

func TestFlattenGroups_CapsAtDropdownRows(t *testing.T) {
	groups := []searchGroup{{Rows: make([]searchRow, 5)}, {Rows: make([]searchRow, 6)}}
	if got := len(flattenGroups(groups, 8)); got != 8 {
		t.Errorf("flattenGroups = %d rows, want 8", got)
	}
}

func TestSearchTemplates_EscapeTheQueryAndNameNoResults(t *testing.T) {
	pages, err := parsePages()
	if err != nil {
		t.Fatalf("parsePages: %v", err)
	}
	data := searchPage{chrome: chrome{Title: "Search"}, Query: `<script>alert(1)</script>`, Empty: true}
	var full bytes.Buffer
	if err := pages["search"].ExecuteTemplate(&full, "layout", data); err != nil {
		t.Fatalf("rendering search: %v", err)
	}
	for _, want := range []string{
		`No results for <strong class="mono">&lt;script&gt;alert(1)&lt;/script&gt;</strong>.`,
		"Results are limited to the repositories you may read.",
	} {
		if !strings.Contains(full.String(), want) {
			t.Errorf("search page lacks %q", want)
		}
	}
	if strings.Contains(full.String(), "<script>alert(1)") {
		t.Error("the search page rendered the query as markup")
	}

	data.Dropdown = []searchRow{{Kind: "package", Label: `<b>x</b>`, Href: "/ui/r/x", Repository: "x", Protocol: "oci"}}
	var drop bytes.Buffer
	if err := pages["search"].ExecuteTemplate(&drop, "search-dropdown", data); err != nil {
		t.Fatalf("rendering dropdown: %v", err)
	}
	if strings.Contains(drop.String(), "<b>x</b>") || !strings.Contains(drop.String(), "&lt;b&gt;x&lt;/b&gt;") {
		t.Errorf("dropdown did not escape a result label:\n%s", drop.String())
	}
}
