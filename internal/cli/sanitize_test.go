package cli

import "testing"

// TestSanitizeCell pins the diagnostic-cell sanitiser: terminal escape
// sequences disappear, remaining control characters become spaces, and
// printable text (including UTF-8) is untouched.
func TestSanitizeCell(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"CSI colour", "\x1b[31mred\x1b[0m", "red"},
		{"OSC title BEL", "\x1b]0;TITLE\x07after", "after"},
		{"OSC title ST", "\x1b]0;TITLE\x1b\\after", "after"},
		{"OSC in the middle", "before\x1b]2;x\x07after", "beforeafter"},
		{"bare ESC", "a\x1bb", "a b"},
		{"newline", "a\nb", "a b"},
		{"tab", "a\tb", "a b"},
		{"C1 control", "a\u0085b", "a b"},
		{"DEL", "a\x7fb", "a b"},
		{"plain text", "connection refused \u00b7 caf\u00e9", "connection refused \u00b7 caf\u00e9"},
		{"unterminated CSI", "red\x1b[31", "red"},
		{"unterminated OSC", "red\x1b]0;TITLE", "red"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitizeCell(tt.in); got != tt.want {
				t.Errorf("sanitizeCell(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
