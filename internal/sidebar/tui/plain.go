package tui

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Plain makes text safe to show as one terminal line. Message bodies and
// reasons come from agents and may hold CRLF line ends, colored test output or
// other escape sequences, which would overwrite the line, restyle the whole
// pane or drive the terminal. It keeps the first line and drops escape
// sequences and control characters; a tab becomes a space.
func Plain(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		switch {
		case r == '\x1b':
			i = skipEscape(s, i)
		case r == '\t':
			b.WriteByte(' ')
		case !unicode.IsControl(r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// skipEscape returns the index just past the escape sequence whose ESC ends
// at i: CSI (ESC [ ... final byte), OSC (ESC ] ... BEL or ESC \) or a
// two-character sequence.
func skipEscape(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		for i++; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return i
	case ']':
		for i++; i < len(s); i++ {
			if s[i] == '\a' {
				return i + 1
			}
			if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return i
	}
	_, size := utf8.DecodeRuneInString(s[i:])
	return i + size
}
