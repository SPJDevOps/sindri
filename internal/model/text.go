package model

import (
	"strings"
	"unicode/utf8"
)

// isControl reports whether r is a C0 control (tab and newline included), DEL
// or a C1 control: what a terminal may obey as an escape sequence.
func isControl(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f)
}

// HasControl reports whether s holds a control character or is not valid
// UTF-8. Text that pip prints to a user's terminal, such as a yank reason,
// must pass it.
func HasControl(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	return strings.IndexFunc(s, isControl) >= 0
}

// SanitizeText removes control characters and invalid UTF-8 from s, then cuts
// it to at most maxBytes on a rune boundary. It is for text from an untrusted
// upstream.
func SanitizeText(s string, maxBytes int) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == utf8.RuneError && size <= 1 || isControl(r) {
			continue
		}
		if b.Len()+size > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
