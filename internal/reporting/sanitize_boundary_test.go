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

func TestSanitizeControlStringsAndBreaks(t *testing.T) {
	cases := []struct{ name, in, inline, block string }{
		{"osc_bel", "a\x1b]0;title\x07b", "ab", "ab"},
		{"osc_st", "a\x1b]8;;http://x\x1b\\b", "ab", "ab"},
		{"osc_c1_st_byte", "a\x1b]0;t\x9cb", "ab", "ab"},
		{"osc_c1_st_rune", "a\x1b]0;t\u009cb", "ab", "ab"},
		{"osc_unterminated", "a\x1b]0;title", "a", "a"},
		{"osc_esc_without_backslash", "a\x1b]0;t\x1bXb\x07c", "ac", "ac"},
		{"dcs_sos_pm_apc", "a\x1bPx\x07b\x1bXy\x07c\x1b^z\x07d\x1b_w\x07e", "abcde", "abcde"},
		{"c1_csi_byte", "a\x9b31mb", "ab", "ab"},
		{"c1_csi_rune", "a\u009b31mb", "ab", "ab"},
		{"c1_osc_byte", "a\x9d0;t\x07b", "ab", "ab"},
		{"c1_dcs_rune", "a\u0090q\u009cb", "ab", "ab"},
		{"c1_other_byte", "a\x85b", "ab", "ab"},
		{"c1_lowest_byte", "a\x80b", "ab", "ab"},
		{"c1_highest_byte_is_apc", "a\x9fb\x07c", "ac", "ac"},
		{"byte_above_c1", "a\xa0b", "a\ufffdb", "a\ufffdb"},
		{"osc_esc_at_end", "a\x1b]0;t\x1b", "a", "a"},
		{"osc_st_at_end", "a\x1b]0;t\x1b\\", "a", "a"},
		{"invalid_utf8", "a\xffb", "a\ufffdb", "a\ufffdb"},
		{"crlf", "a\r\nb", "a b", "a\nb"},
		{"bare_cr", "a\rb", "a b", "a b"},
		{"cr_at_end", "a\r", "a ", "a "},
		{"lf", "a\nb", "a b", "a\nb"},
		{"tab", "a\tb", "a b", "a\tb"},
		{"nul_and_del", "a\x00\x7fb", "ab", "ab"},
		{"marks", "a\u061c\u200e\u200fb", "ab", "ab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeInline(tc.in); got != tc.inline {
				t.Errorf("SanitizeInline(%q) = %q, want %q", tc.in, got, tc.inline)
			}
			if got := SanitizeBlock(tc.in); got != tc.block {
				t.Errorf("SanitizeBlock(%q) = %q, want %q", tc.in, got, tc.block)
			}
		})
	}
}
