package cli

import (
	"strings"
	"unicode/utf8"
)

// sanitizeCell renders a diagnostic string safe to print in a text-table cell.
// A daemon report can carry text from a remote endpoint, and an unchanged
// escape sequence would move the cursor, recolour the rest of the table or set
// the window title. ANSI CSI and OSC sequences are removed, and every other
// control character (C0, DEL, C1) becomes a space. Printable runes, including
// multi-byte UTF-8, pass through untouched. An escape sequence left unterminated
// at the end of the string is dropped with its tail: there is nothing printable
// to keep.
func sanitizeCell(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && (s[i+1] == '[' || s[i+1] == ']') {
			if s[i+1] == '[' {
				// CSI: ESC '[' parameter bytes, intermediate bytes, final byte.
				j := i + 2
				for j < len(s) && s[j] >= 0x30 && s[j] <= 0x3f {
					j++
				}
				for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
					j++
				}
				if j < len(s) && s[j] >= 0x40 && s[j] <= 0x7e {
					i = j + 1
					continue
				}
				return b.String() // unterminated CSI: drop the tail
			}
			// OSC: ESC ']' ... BEL or ST (ESC '\').
			end := -1
			for j := i + 2; j < len(s); j++ {
				if s[j] == 0x07 {
					end = j + 1
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					end = j + 2
					break
				}
			}
			if end < 0 {
				return b.String() // unterminated OSC: drop the tail
			}
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}
