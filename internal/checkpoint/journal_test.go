//go:build darwin || linux || windows

package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecoveryPICT(t *testing.T) {
	table, err := os.ReadFile("../../verification/pict/checkpoint.tsv")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range strings.Split(strings.TrimSpace(string(table)), "\n")[1:] {
		factors := strings.Fields(row)
		if len(factors) != 3 {
			t.Fatalf("invalid PICT row %q", row)
		}
		t.Run(strings.Join(factors, "/"), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "campaign.jsonl")
			journal, err := Open[int](path, "campaign")
			if err != nil {
				t.Fatal(err)
			}
			count := 1
			if factors[2] == "multiple" {
				count = 3
			}
			for i := range count {
				if err := journal.Put(fmt.Sprint(i), i); err != nil {
					t.Fatal(err)
				}
			}
			if err := journal.Close(); err != nil {
				t.Fatal(err)
			}
			complete := readFile(t, path)
			switch factors[1] {
			case "torn":
				// The newline is the record commit marker even for otherwise valid JSON.
				appendFile(t, path, `{"key":"tail","result":42}`)
			case "invalid":
				appendFile(t, path, "{\"key\":\"tail\"}\n")
			}
			before := readFile(t, path)
			fingerprint := "campaign"
			if factors[0] == "different" {
				fingerprint = "other"
			}
			resumed, err := Open[int](path, fingerprint)
			if factors[0] == "different" || factors[1] == "invalid" {
				want := ErrCorrupt
				if factors[0] == "different" {
					want = ErrFingerprint
				}
				if !errors.Is(err, want) || resumed != nil {
					t.Fatalf("Open = %v, %v, want %v", resumed, err, want)
				}
				if readFile(t, path) != before {
					t.Fatal("failed recovery changed the journal")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = resumed.Close() })
			if readFile(t, path) != complete {
				t.Fatal("recovery did not truncate exactly the torn tail")
			}
			for i := range count {
				if got, ok := resumed.Get(fmt.Sprint(i)); !ok || got != i {
					t.Fatalf("Get(%d) = %d, %t", i, got, ok)
				}
			}
			if _, ok := resumed.Get("tail"); ok {
				t.Fatal("torn result appeared after recovery")
			}
			if err := resumed.Put("tail", 42); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPutSnapshotsAndRejectsConflicts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "campaign.jsonl")
	journal, err := Open[map[string][]int](path, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	original := map[string][]int{"tests": {1}}
	if err := journal.Put("mutation", original); err != nil {
		t.Fatal(err)
	}
	serialized := readFile(t, path)
	if err := journal.Put("mutation", original); err != nil {
		t.Fatal(err)
	}
	original["tests"][0] = 2
	if err := journal.Put("mutation", original); err == nil {
		t.Fatal("conflicting value accepted")
	}
	got, ok := journal.Get("mutation")
	if !ok || got["tests"][0] != 1 {
		t.Fatalf("saved result changed: %v, %t", got, ok)
	}
	got["tests"][0] = 3
	if value, ok := journal.Get("mutation"); !ok || value["tests"][0] != 1 {
		t.Fatalf("mutating returned value changed snapshot: %v, %t", value, ok)
	}
	if readFile(t, path) != serialized {
		t.Fatal("duplicate or conflicting Put appended a record")
	}
}

func TestConcurrentPutAndResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "campaign.jsonl")
	journal, err := Open[int](path, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	const results = 16
	var workers sync.WaitGroup
	for i := range results {
		workers.Go(func() {
			key := fmt.Sprint(i)
			if err := journal.Put(key, i); err != nil {
				t.Errorf("Put: %v", err)
				return
			}
			if got, ok := journal.Get(key); !ok || got != i {
				t.Errorf("Get(%d) = %d, %t", i, got, ok)
			}
		})
	}
	workers.Wait()
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := journal.Put("after-close", 1); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Put after Close returned %v", err)
	}
	resumed, err := Open[int](path, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resumed.Close() })
	for i := range results {
		if got, ok := resumed.Get(fmt.Sprint(i)); !ok || got != i {
			t.Fatalf("reopened Get(%d) = %d, %t", i, got, ok)
		}
	}
}

func TestLockAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "campaign.jsonl")
	journal, err := Open[int](path, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	if err := journal.Put("known", 5); err != nil {
		t.Fatal(err)
	}
	run := func(expect string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockChild$")
		cmd.Env = append(os.Environ(), "TMT_JOURNAL_TEST_FILE="+path, "TMT_JOURNAL_TEST_EXPECT="+expect)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child: %v\n%s", err, output)
		}
	}
	run("locked")
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	run("resumed")
}

func TestCloseRacingWithWritersPreservesEveryAcknowledgement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "campaign.jsonl")
	journal, err := Open[int](path, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Put("before", 42); err != nil {
		t.Fatal(err)
	}
	const count = 16
	begin := make(chan struct{})
	acknowledged := make(chan int, count)
	var workers sync.WaitGroup
	for i := range count {
		workers.Go(func() {
			<-begin
			key := fmt.Sprint(i)
			if err := journal.Put(key, i); err == nil {
				acknowledged <- i
			} else if !errors.Is(err, os.ErrClosed) {
				t.Errorf("Put(%s): %v", key, err)
			}
			journal.Get(key)
		})
	}
	close(begin)
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	workers.Wait()
	close(acknowledged)
	resumed, err := Open[int](path, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resumed.Close() })
	if got, ok := resumed.Get("before"); !ok || got != 42 {
		t.Fatalf("initial acknowledgement lost: %v, %t", got, ok)
	}
	for i := range acknowledged {
		if got, ok := resumed.Get(fmt.Sprint(i)); !ok || got != i {
			t.Errorf("lost Put(%d) after Close: %d, %t", i, got, ok)
		}
	}
}

func TestOpenWithMetadataReportsMismatchDiff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.jsonl")
	j, err := OpenWithMetadata[int](path, "fp-1", map[string]string{
		"test":       `""`,
		"files_hash": "aaa111",
		"network":    "inherit",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = OpenWithMetadata[int](path, "fp-2", map[string]string{
		"test":       `"^TestA$"`,
		"files_hash": "bbb222",
		"network":    "inherit",
	})
	if !errors.Is(err, ErrFingerprint) {
		t.Fatalf("expected ErrFingerprint, got %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, `test: "" -> "^TestA$"`) || !strings.Contains(msg, "files changed") {
		t.Fatalf("expected actionable diff in fingerprint error, got %q", msg)
	}
	if strings.Contains(msg, "network") {
		t.Fatalf("unchanged metadata key should not appear in diff: %q", msg)
	}
}

func TestLockChild(t *testing.T) {
	path := os.Getenv("TMT_JOURNAL_TEST_FILE")
	if path == "" {
		t.Skip("subprocess helper")
	}
	journal, err := Open[int](path, "campaign")
	if os.Getenv("TMT_JOURNAL_TEST_EXPECT") == "locked" {
		if !errors.Is(err, ErrLocked) || journal != nil {
			t.Fatalf("Open = %v, %v, want locked", journal, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	if got, ok := journal.Get("known"); !ok || got != 5 {
		t.Fatalf("Get = %d, %t", got, ok)
	}
}

func TestRejectsInvalidCompleteHistory(t *testing.T) {
	for _, test := range []struct{ name, contents string }{
		{"incomplete header", `{"version":1,"fingerprint":"campaign"}`},
		{"unsupported version", "{\"version\":2,\"fingerprint\":\"campaign\"}\n"},
		// A malformed final line is a recoverable torn write (see
		// TestReviewV099TornFinalLineWithNewlineIsRecovered); corruption
		// followed by further records is not.
		{"invalid JSON", "{\"version\":1,\"fingerprint\":\"campaign\"}\n{broken\n{\"key\":\"b\",\"result\":1}\n"},
		{"invalid result type", "{\"version\":1,\"fingerprint\":\"campaign\"}\n{\"key\":\"a\",\"result\":\"x\"}\n"},
		{"conflicting results", "{\"version\":1,\"fingerprint\":\"campaign\"}\n{\"key\":\"a\",\"result\":1}\n{\"key\":\"a\",\"result\":2}\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "campaign.jsonl")
			if err := os.WriteFile(path, []byte(test.contents), 0600); err != nil {
				t.Fatal(err)
			}
			if journal, err := Open[int](path, "campaign"); !errors.Is(err, ErrCorrupt) || journal != nil {
				t.Fatalf("Open = %v, %v, want corrupt", journal, err)
			}
			if readFile(t, path) != test.contents {
				t.Fatal("invalid checkpoint modified")
			}
		})
	}
}

func TestFileSafety(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "campaign.jsonl")
	journal, err := Open[int](path, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		t.Fatalf("unsafe file permissions: %v, %v", info, err)
	}
	link := filepath.Join(dir, "symlink")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{dir, link} {
		if journal, err := Open[int](entry, "campaign"); err == nil || journal != nil {
			t.Errorf("unsafe path %q accepted: %v, %v", entry, journal, err)
		}
	}
}

func TestFailedAppendDoesNotPublishResult(t *testing.T) {
	journal, err := Open[int](filepath.Join(t.TempDir(), "campaign.jsonl"), "campaign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = journal.Close() })
	if err := journal.Put("before", 42); err != nil {
		t.Fatal(err)
	}
	if err := journal.file.Close(); err != nil {
		t.Fatal(err)
	}
	failure := journal.Put("failed", 1)
	if failure == nil {
		t.Fatal("write to closed descriptor succeeded")
	}
	if err := journal.Put("subsequent", 2); err != failure {
		t.Fatalf("subsequent Put = %v, want original persistence error %v", err, failure)
	}
	if _, ok := journal.Get("failed"); ok {
		t.Fatal("failed append became visible")
	}
	if got, ok := journal.Get("before"); !ok || got != 42 {
		t.Fatalf("previous result was lost: %v, %t", got, ok)
	}
}

func TestRejectsSizeLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "campaign.jsonl")
	journal, err := Open[string](path, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	before := readFile(t, path)
	if err := journal.Put("large", strings.Repeat("x", 2<<20)); err == nil {
		t.Fatal("oversized record accepted")
	}
	if readFile(t, path) != before {
		t.Fatal("rejecting oversized record modified checkpoint")
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 256<<20); err != nil {
		t.Fatal(err)
	}
	if journal, err := Open[string](path, "campaign"); err == nil || journal != nil {
		t.Fatalf("oversized checkpoint accepted: %v, %v", journal, err)
	}

	// Exact maxLineSize (1<<20) boundary tests for header and Put records.
	const exactMaxLine = 1 << 20
	// Header of exact maxLineSize vs maxLineSize+1 (note validText caps fingerprint at 4096, so pad JSON whitespace).
	validHdrPrefix := `{"version":1,"fingerprint":"campaign"`
	validHdrSuffix := "}\n"
	exactHdr := validHdrPrefix + strings.Repeat(" ", exactMaxLine-len(validHdrPrefix)-len(validHdrSuffix)) + validHdrSuffix
	exactHdrPath := filepath.Join(t.TempDir(), "exact-hdr.jsonl")
	if err := os.WriteFile(exactHdrPath, []byte(exactHdr), 0600); err != nil {
		t.Fatal(err)
	}
	if j, err := Open[string](exactHdrPath, "campaign"); err != nil {
		t.Fatalf("exact maxLineSize header rejected: %v", err)
	} else {
		_ = j.Close()
	}
	overHdr := validHdrPrefix + strings.Repeat(" ", exactMaxLine+1-len(validHdrPrefix)-len(validHdrSuffix)) + validHdrSuffix
	overHdrPath := filepath.Join(t.TempDir(), "over-hdr.jsonl")
	if err := os.WriteFile(overHdrPath, []byte(overHdr), 0600); err != nil {
		t.Fatal(err)
	}
	if j, err := Open[string](overHdrPath, "campaign"); !errors.Is(err, ErrCorrupt) || j != nil {
		t.Fatalf("maxLineSize+1 header accepted: %v, %v", j, err)
	}

	// Put record of exact maxLineSize vs maxLineSize+1, and data of exact maxLineSize.
	linePath := filepath.Join(t.TempDir(), "exact-line.jsonl")
	lj, err := Open[string](linePath, "campaign")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lj.Close() })
	// json.Marshal(string) adds 2 quotes; record wrapper `{"key":"k","result":"","gen":1}` + `\n` adds 31 bytes total around raw string.
	const wrapperOverhead = len(`{"key":"k","result":"","gen":1}` + "\n")
	if err := lj.Put("k", strings.Repeat("a", exactMaxLine-wrapperOverhead)); err != nil {
		t.Fatalf("Put of exact maxLineSize line rejected: %v", err)
	}
	if err := lj.Put("k2", strings.Repeat("a", exactMaxLine-wrapperOverhead)); err == nil {
		// "k2" adds 1 byte -> exactMaxLine + 1!
		t.Fatalf("Put of maxLineSize+1 line accepted")
	}
	// len(data) == exactMaxLine (raw string of exactMaxLine - 2 quotes) must be rejected at len(data) >= maxLineSize.
	if err := lj.Put("k3", strings.Repeat("a", exactMaxLine-2)); err == nil {
		t.Fatalf("Put with len(data) == maxLineSize accepted")
	}
}

func TestGenerationReadLatest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gen.jsonl")
	j1, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j1.Put("k1", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := j1.Put("k2", "v2"); err != nil {
		t.Fatal(err)
	}
	if err := j1.Close(); err != nil {
		t.Fatal(err)
	}

	// Second generation reuses k1 via Touch, replaces k2 with k3 (simulating changed test inventory).
	j2, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j2.Touch("k1"); err != nil {
		t.Fatal(err)
	}
	if err := j2.Put("k3", "v3"); err != nil {
		t.Fatal(err)
	}
	// Cache still retains k2 from gen 1 for future resume.
	if got, ok := j2.Get("k2"); !ok || got != "v2" {
		t.Fatalf("Get(k2) = %q, %t; want v2, true", got, ok)
	}
	if err := j2.Close(); err != nil {
		t.Fatal(err)
	}

	latest, _, err := ReadLatestWithMetadata[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest) != 2 || latest[0] != "v1" || latest[1] != "v3" {
		t.Fatalf("ReadLatestWithMetadata = %v, want [v1 v3]", latest)
	}

	// Third generation with 0 findings (MarkGeneration) supersedes gen 2 for --report-only,
	// while keeping older cache records intact for Get.
	j3, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j3.MarkGeneration(); err != nil {
		t.Fatal(err)
	}
	if got, ok := j3.Get("k1"); !ok || got != "v1" {
		t.Fatalf("Get(k1) after empty gen = %q, %t; want v1, true", got, ok)
	}
	if err := j3.Close(); err != nil {
		t.Fatal(err)
	}
	emptyLatest, _, err := ReadLatestWithMetadata[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if len(emptyLatest) != 0 {
		t.Fatalf("ReadLatestWithMetadata after empty gen = %v, want []", emptyLatest)
	}

	// Legacy journal without gen field returns all records.
	legacyPath := filepath.Join(t.TempDir(), "legacy.jsonl")
	legacyData := "{\"version\":1,\"fingerprint\":\"fp\"}\n{\"key\":\"a\",\"result\":\"va\"}\n{\"key\":\"b\",\"result\":\"vb\"}\n"
	if err := os.WriteFile(legacyPath, []byte(legacyData), 0600); err != nil {
		t.Fatal(err)
	}
	legacyOut, _, err := ReadLatestWithMetadata[string](legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyOut) != 2 || legacyOut[0] != "va" || legacyOut[1] != "vb" {
		t.Fatalf("legacy ReadLatestWithMetadata = %v, want [va vb]", legacyOut)
	}
}

func TestGenerationScopedMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.jsonl")
	j1, err := OpenWithMetadata[string](path, "fp", map[string]string{"dir": "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := j1.MarkGenerationWithMeta(map[string]string{"weakened_checks": `{"skipped_reason":"incompatible_previous_tests"}`}); err != nil {
		t.Fatal(err)
	}
	if err := j1.Close(); err != nil {
		t.Fatal(err)
	}

	got1, meta1, err := ReadLatestWithMetadata[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got1) != 0 || meta1["dir"] != "/repo" || meta1["weakened_checks"] != `{"skipped_reason":"incompatible_previous_tests"}` {
		t.Fatalf("gen1 ReadLatestWithMetadata = %v, %v", got1, meta1)
	}

	// PublishFinalWithMeta advances generation and replaces generation-scoped metadata.
	j2, err := OpenWithMetadata[string](path, "fp", map[string]string{"dir": "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := j2.PublishFinalWithMeta([]struct {
		Key    string
		Result string
	}{{Key: "f1", Result: "val1"}}, map[string]string{"weakened_checks": `{"evaluated":3,"weakened":1}`}); err != nil {
		t.Fatal(err)
	}
	if err := j2.Close(); err != nil {
		t.Fatal(err)
	}

	got2, meta2, err := ReadLatestWithMetadata[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got2) != 1 || got2[0] != "val1" || meta2["weakened_checks"] != `{"evaluated":3,"weakened":1}` {
		t.Fatalf("gen2 ReadLatestWithMetadata = %v, %v", got2, meta2)
	}

	// Subsequent MarkGeneration without meta must NOT inherit stale generation meta from gen2.
	j3, err := OpenWithMetadata[string](path, "fp", map[string]string{"dir": "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := j3.MarkGeneration(); err != nil {
		t.Fatal(err)
	}
	if err := j3.Close(); err != nil {
		t.Fatal(err)
	}

	_, meta3, err := ReadLatestWithMetadata[string](path)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := meta3["weakened_checks"]; leaked {
		t.Fatalf("stale weakened_checks leaked into gen3: %v", meta3)
	}

	// Uncommitted report records (crash before trailing gen commit line) must NOT supersede the last committed generation,
	// and reopening after such a crash must advance j.gen past the orphaned report generation.
	uncommittedPath := filepath.Join(t.TempDir(), "uncommitted.jsonl")
	uj, err := OpenWithMetadata[string](uncommittedPath, "fp", map[string]string{"dir": "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := uj.PublishFinalWithMeta([]struct {
		Key    string
		Result string
	}{{Key: "ok", Result: "committed"}}, map[string]string{"weakened_checks": `{"evaluated":2}`}); err != nil {
		t.Fatal(err)
	}
	if err := uj.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash mid-way through gen 3 PublishFinalWithMeta before its trailing "gen" commit line was written.
	appendFile(t, uncommittedPath, "{\"kind\":\"report\",\"key\":\"partial\",\"result\":\"\\\"half\\\"\",\"gen\":3}\n")
	gotCommitted, metaCommitted, err := ReadLatestWithMetadata[string](uncommittedPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotCommitted) != 1 || gotCommitted[0] != "committed" || metaCommitted["weakened_checks"] != `{"evaluated":2}` {
		t.Fatalf("uncommitted report generation leaked: got %v, meta=%v", gotCommitted, metaCommitted)
	}
	ujReopen, err := OpenWithMetadata[string](uncommittedPath, "fp", map[string]string{"dir": "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if ujReopen.gen != 4 {
		t.Fatalf("expected reopened gen=4 past orphaned gen 3, got %d", ujReopen.gen)
	}
	_ = ujReopen.Close()

	// Corrupt gen meta record (empty key) is rejected by both Open and ReadLatestWithMetadata.
	corruptPath := filepath.Join(t.TempDir(), "corrupt-meta.jsonl")
	if err := os.WriteFile(corruptPath, []byte("{\"version\":1,\"fingerprint\":\"fp\"}\n{\"kind\":\"gen\",\"gen\":1,\"meta\":{\"\":\"bad\"}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadLatestWithMetadata[string](corruptPath); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt on empty meta key, got %v", err)
	}
	if _, err := Open[string](corruptPath, "fp"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected Open ErrCorrupt on empty meta key, got %v", err)
	}

	// Exact maxLineSize and maxFileSize boundary checks for encodeGenLine and MarkGenerationWithMeta.
	capPath := filepath.Join(t.TempDir(), "cap-meta.jsonl")
	cj, err := Open[string](capPath, "fp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cj.Close() })
	// {"kind":"gen","gen":1,"meta":{"k":"..."}} + "\n" wraps raw string with 38 bytes of overhead.
	const genMetaWrapper = len(`{"kind":"gen","gen":1,"meta":{"k":""}}` + "\n")
	if _, err := encodeGenLine(1, map[string]string{"k": strings.Repeat("m", maxLineSize-genMetaWrapper)}); err != nil {
		t.Fatalf("encodeGenLine exact maxLineSize rejected: %v", err)
	}
	if _, err := encodeGenLine(1, map[string]string{"k": strings.Repeat("m", maxLineSize-genMetaWrapper+1)}); err == nil {
		t.Fatalf("encodeGenLine maxLineSize+1 accepted")
	}
	// MarkGenerationWithMeta exact maxFileSize vs maxFileSize+1.
	const gen1LineLen = int64(len(`{"kind":"gen","gen":1}` + "\n"))
	cj.size = maxFileSize - gen1LineLen + 1
	if err := cj.MarkGenerationWithMeta(nil); err == nil {
		t.Fatalf("MarkGenerationWithMeta exceeding maxFileSize by 1 accepted")
	}
	cj.size = maxFileSize - gen1LineLen
	if err := cj.MarkGenerationWithMeta(nil); err != nil {
		t.Fatalf("MarkGenerationWithMeta at exact maxFileSize rejected: %v", err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func appendFile(t *testing.T, path, contents string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(contents); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestJournalInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit")
	j, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Put("key", "wrong"); err != nil {
		t.Fatal(err)
	}
	if err := j.Put("key:parallel-kill", "provisional"); err != nil {
		t.Fatal(err)
	}
	if err := j.Put("key2", "other"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := j.Invalidate("key"); err != nil {
			t.Fatal(err)
		}
		if !j.Invalidated("key") || j.Invalidated("other") {
			t.Fatal("lost invalidation")
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if !j.Invalidated("key") {
		t.Fatal("lost invalidation on restart")
	}
	if _, ok := j.Get("key:parallel-kill"); ok {
		t.Fatal("provisional kill survived invalidation")
	}
	if _, ok := j.Get("key"); ok {
		t.Fatal("reused invalidated value")
	}
	if got, err := ReadAll[string](path); err != nil || len(got) != 1 || got[0] != "other" {
		t.Fatal(got, err)
	}
	if err := j.Put("key", "corrected"); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadAll[string](path); err != nil || len(got) != 2 || got[1] != "corrected" {
		t.Fatal(got, err)
	}
}

func TestJournalInvalidationAfterReplacement(t *testing.T) {
	for _, key := range []string{"key", "key:parallel-kill"} {
		t.Run(key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "journal")
			j, err := Open[string](path, "fp")
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			for _, value := range []string{"first", "replacement"} {
				if err := j.Put(key, value); err != nil {
					t.Fatal(err)
				}
				if err := j.Invalidate("key"); err != nil {
					t.Fatal(err)
				}
				if _, ok := j.Get(key); ok {
					t.Error("retained", value)
				}
				size := j.size
				if err := j.Invalidate("key"); err != nil || j.size != size {
					t.Fatal("redundant invalidation", err)
				}
			}
			if err := j.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open[string](path, "fp")
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if _, ok := reopened.Get(key); ok || !reopened.Invalidated("key") {
				t.Fatal("lost second invalidation on restart")
			}
		})
	}
}

func TestJournalInvalidationOnlyGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint")
	j, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Put("edit:x:1", "old"); err != nil {
		t.Fatal(err)
	}
	if err := j.PublishFinal([]struct{ Key, Result string }{{"item", "completed"}}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if !j.OnlyEarlierRuns() {
		t.Fatal("unexpected current work")
	}
	if err := j.Touch("edit:x:1"); err != nil {
		t.Fatal(err)
	}
	if err := j.Invalidate("edit:x"); err != nil {
		t.Fatal(err)
	}
	if j.OnlyEarlierRuns() {
		t.Error("lost the current generation's invalidation")
	}
	got, _, status, err := ReadLatestWithStatus[string](path)
	if err != nil || len(got) != 1 || got[0] != "completed" || status.Committed {
		t.Fatal(got, status, err)
	}
	if err := j.PublishFinal([]struct{ Key, Result string }{{"item", "corrected"}}); err != nil {
		t.Fatal(err)
	}
	got, _, status, err = ReadLatestWithStatus[string](path)
	if err != nil || len(got) != 1 || got[0] != "corrected" || !status.Committed {
		t.Fatal(got, status, err)
	}
}

func TestJournalInvalidationNested(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint")
	j, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, key := range []string{"edit:x:1:parallel", "edit:x:11", "edit:xx", "edit:x:1"} {
		if err := j.Put(key, key); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Invalidate("edit:x:1"); err != nil {
		t.Fatal(err)
	}
	if err := j.Put("edit:x:1:parallel", "replacement"); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadAll[string](path); err != nil || strings.Join(got, ",") != "edit:x:11,edit:xx,replacement" {
		t.Fatal(got, err)
	}
	if err := j.Invalidate("edit:x"); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadAll[string](path); err != nil || strings.Join(got, ",") != "edit:xx" {
		t.Fatal(got, err)
	}
}
