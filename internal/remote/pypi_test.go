package remote

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestAbsolutizePyPIFileURLs_ResolvesAgainstThePage(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		page string
		link string
		want string
	}{
		{"parent-relative link against a nested page", "http://h/alice/prod/+simple/demo/", "../../+f/ab/d.whl", "http://h/alice/prod/+f/ab/d.whl"},
		{"absolute link is left unchanged", "http://h/alice/prod/+simple/demo/", "https://files.example.net/d.whl", "https://files.example.net/d.whl"},
		{"root-relative link keeps the page origin", "http://h/alice/prod/+simple/demo/", "/x/y/d.whl", "http://h/x/y/d.whl"},
		{"page after a redirect is the base", "http://h/idx/v2/demo/", "../../+f/d.whl", "http://h/idx/+f/d.whl"},
		{"fragment survives", "http://h/s/demo/", "../f/d.whl#sha256=ab", "http://h/s/f/d.whl#sha256=ab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			page, err := url.Parse(tc.page)
			if err != nil {
				t.Fatal(err)
			}
			in, _ := json.Marshal(map[string]any{
				"name": "demo", "extra": 7,
				"files": []map[string]any{{"filename": "d.whl", "url": tc.link, "hashes": map[string]string{"sha256": "ab"}}},
			})
			out, err := absolutizePyPIFileURLs(in, page)
			if err != nil {
				t.Fatalf("absolutize: %v", err)
			}
			idx, err := parsePyPIIndex(out)
			if err != nil || len(idx.Files) != 1 {
				t.Fatalf("parse: %v, %d files", err, len(idx.Files))
			}
			if idx.Files[0].URL != tc.want {
				t.Fatalf("url = %q, want %q", idx.Files[0].URL, tc.want)
			}
			if idx.Files[0].Hashes["sha256"] != "ab" {
				t.Fatalf("hashes lost: %v", idx.Files[0].Hashes)
			}
		})
	}
}

func TestParsePyPIIndex_YankedCarriesTheReason(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		yanked     string
		wantYanked bool
		wantReason string
	}{
		{name: "absent", yanked: ``, wantYanked: false},
		{name: "false", yanked: `,"yanked":false`, wantYanked: false},
		{name: "true has no reason", yanked: `,"yanked":true`, wantYanked: true},
		{name: "string is the reason", yanked: `,"yanked":"leaks a token"`, wantYanked: true, wantReason: "leaks a token"},
		{name: "empty string is not yanked, as pip reads it", yanked: `,"yanked":""`, wantYanked: false},
		{name: "escape sequence is stripped", yanked: `,"yanked":"bad\u001b[2J\u009b!"`, wantYanked: true, wantReason: "bad[2J!"},
		{name: "reason of only controls stays yanked", yanked: `,"yanked":"\u001b\u0007\n"`, wantYanked: true, wantReason: ""},
		{name: "reason is capped on a rune boundary", yanked: `,"yanked":"` + strings.Repeat("a", 1023) + `é"`, wantYanked: true, wantReason: strings.Repeat("a", 1023)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := `{"name":"a","files":[{"filename":"a-1.0.tar.gz","url":"u","hashes":{}` + tc.yanked + `}]}`
			idx, err := parsePyPIIndex([]byte(body))
			if err != nil {
				t.Fatal(err)
			}
			f := idx.Files[0]
			if f.Yanked != tc.wantYanked || f.YankReason != tc.wantReason {
				t.Fatalf("Yanked, YankReason = %v, %q; want %v, %q", f.Yanked, f.YankReason, tc.wantYanked, tc.wantReason)
			}
		})
	}
}
