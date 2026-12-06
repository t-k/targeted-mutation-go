package checkpoint

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// ReadLatestWithMetadata must trust report records only when their generation
// has a commit marker. Journal itself never reuses the generation of a torn
// final report (restore advances past it), so the journal is written by hand
// here to pin the reader's own guard: generation 2 has a report record and a
// plain result but no marker.
func TestReadLatestIgnoresReportsOfUncommittedGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torn.jsonl")
	data := `{"version":1,"fingerprint":"fp"}` + "\n" +
		`{"key":"a","result":"va","gen":1}` + "\n" +
		`{"kind":"gen","gen":1}` + "\n" +
		`{"kind":"report","key":"r","result":"stale","gen":2}` + "\n" +
		`{"key":"b","result":"vb","gen":2}` + "\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	latest, _, err := ReadLatestWithMetadata[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(latest, []string{"vb"}) {
		t.Fatalf("ReadLatestWithMetadata = %q, want [vb] (reports of an uncommitted generation must be ignored)", latest)
	}
}
