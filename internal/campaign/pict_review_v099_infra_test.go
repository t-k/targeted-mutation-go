package campaign

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// loadPICTTable reads verification/pict/<file>, checks that its header is
// columns, and returns the data rows. scripts/check-pict.py verifies the same
// file against its .pict model and .seed.tsv.
func loadPICTTable(t *testing.T, file string, columns ...string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "verification", "pict", file))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n")), "\n")
	if got := strings.Split(lines[0], "\t"); !slices.Equal(got, columns) {
		t.Fatalf("%s: header = %q, want %q", file, got, columns)
	}
	var rows [][]string
	for _, line := range lines[1:] {
		row := strings.Split(line, "\t")
		if len(row) != len(columns) {
			t.Fatalf("%s: row %q has %d columns, want %d", file, line, len(row), len(columns))
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		t.Fatalf("%s: no rows", file)
	}
	return rows
}
