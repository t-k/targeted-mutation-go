package reporting

import "testing"

// The sanitizer moved here from internal/cli; its byte-range boundaries are
// pinned in this package so a mutation of any range limit is caught without
// relying on the CLI's end-to-end tests.
func TestSanitizeEscapeSequenceBoundaries(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"esc_at_end", "a\x1b", "a"},
		// ESC + intermediates (0x20-0x2F) + final (0x30-0x7E).
		{"esc_final_low", "\x1b0X", "X"},
		{"esc_final_high", "\x1b~X", "X"},
		{"esc_intermediate_low", "\x1b AX", "X"},
		{"esc_intermediate_high", "\x1b/AX", "X"},
		{"esc_below_intermediate", "\x1b\x1fAX", "AX"},
		{"esc_final_is_not_intermediate", "\x1b0AX", "AX"},
		{"esc_intermediate_at_end", "a\x1b ", "a"},
		{"esc_final_at_end", "a\x1b c", "a"},
		// CSI: parameters (0x30-0x3F), intermediates (0x20-0x2F), final (0x40-0x7E).
		{"csi_sgr", "\x1b[0;1mX", "X"},
		{"csi_param_low", "\x1b[0mX", "X"},
		{"csi_param_high", "\x1b[?25hX", "X"},
		{"csi_final_is_not_param", "\x1b[@AX", "AX"},
		{"csi_slash_is_not_param", "\x1b[/1mX", "1mX"},
		{"csi_intermediate_low", "\x1b[ qX", "X"},
		{"csi_intermediate_high", "\x1b[1/AX", "X"},
		{"csi_below_intermediate", "\x1b[\x1fAX", "AX"},
		{"csi_final_low", "\x1b[@X", "X"},
		{"csi_final_high", "\x1b[~X", "X"},
		{"csi_param_after_intermediate_is_not_final", "\x1b[ ?X", "?X"},
		{"csi_at_end", "a\x1b[", "a"},
		{"csi_param_at_end", "a\x1b[1", "a"},
		{"csi_intermediate_at_end", "a\x1b[1 ", "a"},
		{"csi_final_at_end", "a\x1b[1m", "a"},
		// Directional formatting ranges U+202A-U+202E and U+2066-U+2069.
		{"bidi_embedding_range", "a\u202a\u202b\u202d\u202eb", "ab"},
		{"bidi_isolate_range", "a\u2066\u2067\u2068\u2069b", "ab"},
		{"below_embedding_range", "a\u2029b", "a\u2029b"},
		{"above_embedding_range", "a\u202fb", "a\u202fb"},
		{"below_isolate_range", "a\u2065b", "a\u2065b"},
		{"above_isolate_range", "a\u206ab", "a\u206ab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeInline(tc.in); got != tc.want {
				t.Fatalf("SanitizeInline(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
