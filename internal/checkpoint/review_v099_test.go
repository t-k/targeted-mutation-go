package checkpoint

import (
	"errors"
	"os"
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

func appendRaw(t *testing.T, path, contents string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(contents); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func newJournalWith(t *testing.T, path, fingerprint string, keys ...string) {
	t.Helper()
	j, err := Open[string](path, fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if err := j.Put(k, "v-"+k); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
}

// A power loss can leave the final line as garbage followed by a newline.
// Only that final line is discarded; earlier corruption stays fatal.
func TestReviewV099TornFinalLineWithNewlineIsRecovered(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cp.jsonl")
	newJournalWith(t, path, "fp", "a", "b")
	appendRaw(t, path, "\x00\x00\x00}\n")
	j, err := Open[string](path, "fp")
	if err != nil {
		t.Fatalf("torn final line must be recovered: %v", err)
	}
	if !j.RecoveredTornTail() {
		t.Fatal("RecoveredTornTail must report the discarded line")
	}
	if v, ok := j.Get("b"); !ok || v != "v-b" {
		t.Fatalf("earlier results lost: %q %v", v, ok)
	}
	if err := j.Put("c", "v-c"); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	all, err := ReadAll[string](path)
	if err != nil || len(all) != 3 {
		t.Fatalf("after recovery: %v %v", all, err)
	}

	mid := filepath.Join(t.TempDir(), "cp.jsonl")
	newJournalWith(t, mid, "fp", "a")
	appendRaw(t, mid, "garbage\n")
	newJournalAppend(t, mid)
	if _, err := Open[string](mid, "fp"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corruption before the last line must stay ErrCorrupt, got %v", err)
	}
}

func newJournalAppend(t *testing.T, path string) {
	t.Helper()
	appendRaw(t, path, `{"key":"z","result":"\"v\"","gen":1}`+"\n")
}

func TestReviewV099OpenOrResetPaths(t *testing.T) {
	t.Run("match-keeps-results", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cp.jsonl")
		newJournalWith(t, path, "fp", "a")
		j, reset, err := OpenOrReset[string](path, "fp")
		if err != nil || reset {
			t.Fatalf("reset=%v err=%v", reset, err)
		}
		defer j.Close()
		if _, ok := j.Get("a"); !ok {
			t.Fatal("result lost on matching fingerprint")
		}
	})
	t.Run("mismatch-resets", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cp.jsonl")
		newJournalWith(t, path, "old", "a")
		j, reset, err := OpenOrReset[string](path, "new")
		if err != nil || !reset {
			t.Fatalf("reset=%v err=%v", reset, err)
		}
		if _, ok := j.Get("a"); ok {
			t.Fatal("stale result survived reset")
		}
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := Open[string](path, "new")
		if err != nil {
			t.Fatalf("reset journal must reopen with the new fingerprint: %v", err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("torn-tail-and-mismatch-resets", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cp.jsonl")
		newJournalWith(t, path, "old", "a")
		appendRaw(t, path, `{"key":"b","res`)
		j, reset, err := OpenOrReset[string](path, "new")
		if err != nil || !reset {
			t.Fatalf("reset=%v err=%v", reset, err)
		}
		defer j.Close()
		if _, ok := j.Get("a"); ok {
			t.Fatal("stale result survived reset")
		}
	})
	t.Run("corrupt-is-not-reset", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "cp.jsonl")
		newJournalWith(t, path, "old", "a")
		appendRaw(t, path, "garbage\n")
		newJournalAppend(t, path)
		if _, _, err := OpenOrReset[string](path, "old"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("corruption must not be silently reset: %v", err)
		}
	})
}

// Codex review: a torn record after a committed generation belongs to an
// interrupted later run, so the latest attempt is not complete.
func TestReviewV099TornTailAfterCommitIsNotComplete(t *testing.T) {
	for _, tail := range []string{`{"key":"x","res`, "\x00\x00}\n"} {
		path := filepath.Join(t.TempDir(), "cp.jsonl")
		j, err := Open[string](path, "fp")
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Put("a", "a"); err != nil {
			t.Fatal(err)
		}
		if err := j.MarkGenerationWithMeta(map[string]string{"complete": "true"}); err != nil {
			t.Fatal(err)
		}
		if err := j.Close(); err != nil {
			t.Fatal(err)
		}
		appendRaw(t, path, tail)
		_, _, status, err := ReadLatestWithStatus[string](path)
		if err != nil {
			t.Fatal(err)
		}
		if status.Committed || !status.TornTail {
			t.Fatalf("tail %q: status %+v", tail, status)
		}
	}
}

// Gemini review: a final publish interrupted after its report records but
// before its generation marker leaves a file that ends in a complete line.
func TestReviewV099InterruptedFinalPublishIsNotComplete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cp.jsonl")
	j, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Put("a", "a"); err != nil {
		t.Fatal(err)
	}
	if err := j.MarkGenerationWithMeta(map[string]string{"complete": "true"}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, status, err := ReadLatestWithStatus[string](path); err != nil || !status.Committed {
		t.Fatalf("committed journal: %+v, %v", status, err)
	}
	appendRaw(t, path, `{"kind":"report","key":"r","result":"x","gen":2}`+"\n")
	out, _, status, err := ReadLatestWithStatus[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if status.Committed || status.TornTail {
		t.Fatalf("interrupted publish: status %+v out %v", status, out)
	}
	// Once the marker arrives the publish is complete.
	appendRaw(t, path, `{"kind":"gen","gen":2,"meta":{"complete":"true"}}`+"\n")
	out, _, status, err = ReadLatestWithStatus[string](path)
	if err != nil || !status.Committed || len(out) != 1 || out[0] != "x" {
		t.Fatalf("completed publish: status %+v out %v err %v", status, out, err)
	}
}
