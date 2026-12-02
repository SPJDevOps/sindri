package model

import (
	"strings"
	"testing"
)

func TestHasControl_FindsWhatATerminalWouldObey(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"Plain", "broken wheel, use 2.1", false},
		{"Unicode", "défekt ☃", false},
		{"Escape", "x\x1b[2Jy", true},
		{"Tab", "a\tb", true},
		{"Newline", "a\nb", true},
		{"NUL", "a\x00b", true},
		{"DEL", "a\x7fb", true},
		{"C1CSI", "a\u009bb", true},
		{"C1Low", "a\u0080b", true},
		{"InvalidUTF8", "a\xffb", true},
		{"NextAfterC1", "a b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasControl(tc.in); got != tc.want {
				t.Fatalf("HasControl(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizeText_StripsControlsAndCapsOnARuneBoundary(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"Plain", "ok", 10, "ok"},
		{"EscapeRemoved", "a\x1b[2Jb", 10, "a[2Jb"},
		{"C1Removed", "a\u009bb", 10, "ab"},
		{"InvalidUTF8Removed", "a\xffb", 10, "ab"},
		{"AllControlsBecomeEmpty", "\x1b\x07", 10, ""},
		{"CapOnRuneBoundary", "aé" + "é", 4, "aé"},
		{"CapExact", "abcd", 4, "abcd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeText(tc.in, tc.max)
			if got != tc.want {
				t.Fatalf("SanitizeText(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
		})
	}
	if got := SanitizeText(strings.Repeat("x", 5000), 1024); len(got) != 1024 {
		t.Fatalf("len = %d, want 1024", len(got))
	}
}
