package checkpoint

import (
	"path/filepath"
	"testing"
)

// S1: readers must be able to tell whether the latest generation was committed.
func TestReviewV099ReadLatestReportsCommitStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cp.jsonl")
	j, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"a", "b", "c"} {
		if err := j.Put(k, k); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.MarkGenerationWithMeta(map[string]string{"complete": "true"}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	out, meta, status, err := ReadLatestWithStatus[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Committed || len(out) != 3 || meta["complete"] != "true" {
		t.Fatalf("committed generation: committed=%v out=%v meta=%v", status.Committed, out, meta)
	}

	// Second run touches one key and is interrupted (no generation marker).
	j, err = Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Touch("a"); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	out, _, status, err = ReadLatestWithStatus[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if status.Committed {
		t.Fatalf("interrupted generation reported as committed (out=%v)", out)
	}
}
