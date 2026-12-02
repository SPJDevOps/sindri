package pypi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
	"github.com/spj/sindri/internal/resolve"
)

func TestIndexEntries_YankedStateComesFromTheFileOrTheUpstreamIndex(t *testing.T) {
	t.Parallel()
	blob, err := model.ParseDigest("sha256:" + strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		resolved   resolve.PyPIProjectFiles
		wantYanked map[string]string // filename -> reason, present only when yanked
	}{
		{
			name: "hosted file yanked with a reason",
			resolved: resolve.PyPIProjectFiles{Files: []registry.PackageFile{
				{Filename: "a-1.0.tar.gz", Version: "1.0", Digest: blob, Yanked: true, YankReason: "leaks a token"},
				{Filename: "a-2.0.tar.gz", Version: "2.0", Digest: blob},
			}},
			wantYanked: map[string]string{"a-1.0.tar.gz": "leaks a token"},
		},
		{
			name: "proxy lists an unplaced yanked file instead of hiding it",
			resolved: resolve.PyPIProjectFiles{Index: &remote.PyPIIndex{Files: []remote.PyPIIndexFile{
				{Filename: "a-1.0.tar.gz", Yanked: true, YankReason: "broken", Size: -1},
				{Filename: "a-2.0.tar.gz", Size: -1},
			}}},
			wantYanked: map[string]string{"a-1.0.tar.gz": "broken"},
		},
		{
			name: "proxy placed file takes yanked from the upstream index",
			resolved: resolve.PyPIProjectFiles{
				Files: []registry.PackageFile{{Filename: "a-1.0.tar.gz", Version: "1.0", Digest: blob}},
				Index: &remote.PyPIIndex{Files: []remote.PyPIIndexFile{{Filename: "a-1.0.tar.gz", Yanked: true, YankReason: "broken"}}},
			},
			wantYanked: map[string]string{"a-1.0.tar.gz": "broken"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := map[string]string{}
			for _, e := range indexEntries(tc.resolved) {
				if e.yanked {
					got[e.filename] = e.yankReason
				}
			}
			if len(got) != len(tc.wantYanked) {
				t.Fatalf("yanked = %v, want %v", got, tc.wantYanked)
			}
			for f, reason := range tc.wantYanked {
				if got[f] != reason {
					t.Fatalf("yanked = %v, want %v", got, tc.wantYanked)
				}
			}
		})
	}
}

func TestYankedJSON_IsFalseTrueOrTheReason(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		entry indexEntry
		want  string
	}{
		{name: "not yanked", entry: indexEntry{}, want: `false`},
		{name: "yanked without reason", entry: indexEntry{yanked: true}, want: `true`},
		{name: "yanked with reason", entry: indexEntry{yanked: true, yankReason: "bad"}, want: `"bad"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(tc.entry.yankedJSON())
			if err != nil {
				t.Fatal(err)
			}
			if string(raw) != tc.want {
				t.Fatalf("yankedJSON = %s, want %s", raw, tc.want)
			}
		})
	}
}

func TestYankedHTMLAttribute_IsEmptyValueWithoutReasonAndEscaped(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		entry indexEntry
		want  string
	}{
		{name: "not yanked", entry: indexEntry{}, want: ""},
		{name: "no reason", entry: indexEntry{yanked: true}, want: ` data-yanked=""`},
		{name: "reason", entry: indexEntry{yanked: true, yankReason: "bad"}, want: ` data-yanked="bad"`},
		{name: "reason is escaped", entry: indexEntry{yanked: true, yankReason: `a"<b>`}, want: ` data-yanked="a&#34;&lt;b&gt;"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.entry.yankedHTML(); got != tc.want {
				t.Fatalf("yankedHTML = %q, want %q", got, tc.want)
			}
		})
	}
}
