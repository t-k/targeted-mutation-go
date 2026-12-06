package cli

import "github.com/t-k/targeted-mutation-go/internal/reporting"

// SanitizeInline strips terminal escape sequences, directional formatting,
// and control characters from single-line report fields. It shares the
// implementation with the Markdown renderer.
func SanitizeInline(s string) string {
	return reporting.SanitizeInline(s)
}

// SanitizeBlock strips terminal escape sequences, directional formatting, and
// unsafe control characters from multi-line text while preserving newlines and tabs.
func SanitizeBlock(s string) string {
	return reporting.SanitizeBlock(s)
}
