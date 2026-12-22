//go:build darwin || linux || windows

package checkpoint

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const orphanReport = `{"kind":"report","key":"r","result":"orphan","gen":7}` + "\n"

func TestBatchRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		wantGen    int
	}{
		{"next generation", strings.Replace(orphanReport, `"gen":7`, `"gen":3`, 1) + "bad\n", 4},
		{"first line lost", "bad\n" + orphanReport, 8},
		{"multiple holes", orphanReport + "bad\n\x00\n" + orphanReport + "bad\n", 8},
		{"report without newline", strings.TrimSuffix(orphanReport, "\n"), 8},
		{"torn marker", orphanReport + `{"kind":"gen"`, 8},
		{"oversized tail", strings.Repeat("\x00", maxLineSize+1), 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "journal")
			newJournalWith(t, path, "fp", "cached")
			appendRaw(t, path, `{"kind":"report","key":"a","result":"published","gen":2}
{"kind":"gen","gen":2,"meta":{"run":"previous"}}
{"key":"b","result":"new cache","gen":3}
`)
			before := readFile(t, path)
			appendRaw(t, path, tc.tail)
			got, meta, status, err := ReadLatestWithStatus[string](path)
			if err != nil || !slices.Equal(got, []string{"published"}) || meta["run"] != "previous" || !status.TornTail || status.Committed {
				t.Errorf("read torn publish: %v %v %+v %v", got, meta, status, err)
			}
			if readFile(t, path) != before+tc.tail {
				t.Fatal("read-only recovery changed the journal")
			}
			j, err := Open[string](path, "fp")
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			if !j.RecoveredTornTail() || j.gen != tc.wantGen || j.size != int64(len(before)) || readFile(t, path) != before {
				t.Fatalf("recovery: torn=%v gen=%d size=%d, want true/%d/%d", j.tornTail, j.gen, j.size, tc.wantGen, len(before))
			}
			if v, ok := j.Get("b"); !ok || v != "new cache" {
				t.Fatal("lost the resume cache")
			}
		})
	}
}

func TestBatchCorruptHistory(t *testing.T) {
	for name, line := range map[string]string{
		"result":           `{"key":"b","result":"new","gen":7}`,
		"ref":              `{"kind":"ref","key":"a","gen":7}`,
		"marker":           `{"kind":"gen","gen":7}`,
		"committed report": `{"kind":"report","key":"r","result":"old","gen":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "journal")
			newJournalWith(t, path, "fp", "a")
			appendRaw(t, path, `{"kind":"gen","gen":1}`+"\n"+orphanReport+strings.Repeat("\x00", maxLineSize+1)+"\nbad\n"+orphanReport+line+"\n")
			before := readFile(t, path)
			if _, _, _, err := ReadLatestWithStatus[string](path); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("ReadLatestWithStatus: %v", err)
			}
			if j, err := Open[string](path, "fp"); !errors.Is(err, ErrCorrupt) {
				if j != nil {
					j.Close()
				}
				t.Fatalf("Open: %v", err)
			}
			if readFile(t, path) != before {
				t.Fatal("corrupt history modified")
			}
		})
	}
}

type batchItem = struct {
	Key    string
	Result string
}

type batchWriter struct {
	*os.File
	fault      string
	syncs      []int64
	hasReports bool
}

func (w *batchWriter) Seek(offset int64, whence int) (int64, error) {
	if w.fault == "seek_fail" {
		return 0, io.ErrUnexpectedEOF
	}
	return w.File.Seek(offset, whence)
}

func (w *batchWriter) Write(p []byte) (int, error) {
	marker := !w.hasReports || len(w.syncs) > 0
	if w.fault == "partial_report" && !marker || w.fault == "partial_gen" && marker {
		n, err := w.File.Write(p[:len(p)/2])
		if err != nil {
			return n, err
		}
		return n, io.ErrShortWrite
	}
	return w.File.Write(p)
}

func (w *batchWriter) Sync() error {
	info, err := w.Stat()
	if err != nil {
		return err
	}
	w.syncs = append(w.syncs, info.Size())
	marker := !w.hasReports || len(w.syncs) > 1
	switch w.fault {
	case "sync1_fail", "torn_mid_batch", "oversize_mid_batch":
		if !marker {
			return io.ErrUnexpectedEOF
		}
	case "sync2_fail":
		if marker {
			return io.ErrUnexpectedEOF
		}
	}
	return w.File.Sync()
}

func TestPublishBatchPICT(t *testing.T) {
	table, err := os.ReadFile("../../verification/pict/checkpoint-batch.tsv")
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(strings.TrimSpace(string(table)), "\n")
	if len(rows) < 2 || strings.TrimSuffix(rows[0], "\r") != "Items\tFault\tHasCache" {
		t.Fatal("invalid checkpoint batch table")
	}
	for _, row := range rows[1:] {
		fields := strings.Fields(row)
		if len(fields) != 3 {
			t.Fatalf("bad row %q", row)
		}
		count, ok := map[string]int{"zero": 0, "single": 1, "many": 400}[fields[0]]
		if !ok || fields[2] != "yes" && fields[2] != "no" {
			t.Fatalf("bad factors %q", row)
		}
		t.Run(strings.Join(fields, "/"), func(t *testing.T) {
			checkPublishBatch(t, count, fields[1], fields[2] == "yes")
		})
	}
}

func TestBatchSeekFailure(t *testing.T) {
	checkPublishBatch(t, 1, "seek_fail", true)
}

func checkPublishBatch(t *testing.T, count int, fault string, cache bool) {
	path := filepath.Join(t.TempDir(), "journal")
	j, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	var cached []string
	if cache {
		if err := j.Put("0", "cached"); err != nil {
			t.Fatal(err)
		}
		cached = []string{"cached"}
	}
	before := readFile(t, path)
	items := make([]batchItem, count)
	var results []string
	var reports strings.Builder
	for i := range items {
		items[i] = batchItem{fmt.Sprint(i), fmt.Sprintf("value-%d", i)}
		results = append(results, items[i].Result)
		fmt.Fprintf(&reports, `{"kind":"report","key":"%d","result":"value-%d","gen":2}`+"\n", i, i)
	}
	marker := `{"kind":"gen","gen":2,"meta":{"run":"current"}}` + "\n"
	w := &batchWriter{File: j.file, fault: fault, hasReports: count > 0}
	j.writer = w
	err = j.PublishFinalWithMeta(items, map[string]string{"run": "current"})
	if len(j.results) != len(cached) || len(j.recordGen) != len(cached) || cache && (string(j.results["0"]) != `"cached"` || j.recordGen["0"] != 1) {
		t.Fatal("publish changed the resume cache")
	}
	var wantSyncs []int64
	reportEnd := int64(len(before) + reports.Len())
	if count > 0 && fault != "partial_report" && fault != "seek_fail" {
		wantSyncs = append(wantSyncs, reportEnd)
	}
	wantSize := int64(len(before))
	switch fault {
	case "none", "sync2_fail":
		wantSyncs = append(wantSyncs, reportEnd+int64(len(marker)))
		wantSize = reportEnd
		if fault == "none" {
			wantSize += int64(len(marker))
		}
	case "partial_gen":
		wantSize = reportEnd
	case "seek_fail", "partial_report", "sync1_fail", "torn_mid_batch", "oversize_mid_batch":
	default:
		t.Fatalf("unknown fault %q", fault)
	}
	if !slices.Equal(w.syncs, wantSyncs) || j.size != wantSize {
		t.Fatalf("sync offsets=%v size=%d, want %v and %d", w.syncs, j.size, wantSyncs, wantSize)
	}
	if fault == "none" {
		if err != nil || j.gen != 2 || j.failure != nil {
			t.Fatalf("publish: gen=%d err=%v", j.gen, err)
		}
	} else {
		if err == nil || j.failure != err || j.gen != 1 || j.PublishFinal(nil) != err || j.Put("extra", "value") != err || j.Touch("0") != err || j.MarkGeneration() != err {
			t.Fatalf("failure was not sticky: gen=%d err=%v failure=%v", j.gen, err, j.failure)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	onDisk := readFile(t, path)
	committed := fault == "none" || fault == "sync2_fail" // A failed sync can leave an intact marker.
	torn := false
	wantGen := 2
	if !cache {
		wantGen = 1
	}
	if committed || count > 0 && fault != "partial_report" && fault != "seek_fail" {
		wantGen = 3
	}
	switch fault {
	case "seek_fail":
		if onDisk != before {
			t.Fatal("seek failure changed the file")
		}
	case "none", "sync2_fail":
		if onDisk != before+reports.String()+marker {
			t.Fatal("incomplete batch behind marker")
		}
	case "sync1_fail", "torn_mid_batch", "oversize_mid_batch":
		if onDisk != before+reports.String() {
			t.Fatal("expected only reports at first sync")
		}
		if fault != "sync1_fail" {
			// Model a hole in the unsynced data with intact records on both sides.
			lines := strings.Split(onDisk[len(before):], "\n")
			lines[count/2] = "bad"
			if fault == "oversize_mid_batch" {
				lines[count/2] = strings.Repeat("\x00", 2*maxLineSize+1)
			}
			onDisk = before + strings.Join(lines, "\n")
			if err := os.WriteFile(path, []byte(onDisk), 0600); err != nil {
				t.Fatal(err)
			}
			torn = true
		}
	case "partial_gen", "partial_report":
		torn = true
		if fault == "partial_report" && strings.Contains(onDisk[len(before):], "\n") {
			wantGen = 3
		}
	}
	got, meta, status, err := ReadLatestWithStatus[string](path)
	want := cached
	if committed {
		want = results
	}
	if err != nil || !slices.Equal(got, want) || status.Committed != committed || status.TornTail != torn || (meta["run"] == "current") != committed {
		t.Fatalf("latest: %d results, meta=%v status=%+v err=%v", len(got), meta, status, err)
	}
	if readFile(t, path) != onDisk {
		t.Fatal("read modified journal")
	}
	resumed, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if torn {
		onDisk = before
	}
	if resumed.RecoveredTornTail() != torn || resumed.gen != wantGen || resumed.size != int64(len(onDisk)) || readFile(t, path) != onDisk {
		t.Fatalf("reopen: torn=%v gen=%d size=%d, want %v/%d/%d", resumed.tornTail, resumed.gen, resumed.size, torn, wantGen, len(onDisk))
	}
	if value, ok := resumed.Get("0"); ok != cache || ok && value != "cached" {
		t.Fatalf("cache: %q %v", value, ok)
	}
}

type stalledWriter struct{ calls int }

func (w *stalledWriter) Write([]byte) (int, error) {
	w.calls++
	if w.calls > 1 {
		return 0, errors.New("retried a stalled write")
	}
	return 0, nil
}

type shortBatchWriter struct{ strings.Builder }

func (w *shortBatchWriter) Write(data []byte) (int, error) {
	return w.Builder.Write(data[:1])
}

func TestBatchWriteFull(t *testing.T) {
	var short shortBatchWriter
	if err := writeFull(&short, []byte("abc")); err != nil || short.String() != "abc" {
		t.Fatalf("short writes: got %q, err=%v", short.String(), err)
	}
	var w stalledWriter
	if err := writeFull(&w, []byte("x")); !errors.Is(err, io.ErrShortWrite) || w.calls != 1 {
		t.Fatalf("stalled writer: calls=%d err=%v", w.calls, err)
	}
}

func TestBatchPreflight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	j, err := Open[string](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	before := readFile(t, path)
	const reportWrapper = `{"kind":"report","key":"a","result":"","gen":2}` + "\n"
	const metaWrapper = `{"kind":"gen","gen":2,"meta":{"k":""}}` + "\n"
	payload := strings.Repeat("v", maxLineSize-len(reportWrapper))
	meta := strings.Repeat("m", maxLineSize-len(metaWrapper))
	items := []batchItem{{"a", payload}}
	rejected := func(items []batchItem, meta string) error {
		t.Helper()
		size := j.size
		err := j.PublishFinalWithMeta(items, map[string]string{"k": meta})
		if err == nil || j.failure != nil || j.gen != 1 || j.size != size || readFile(t, path) != before {
			t.Fatalf("preflight rejection: err=%v gen=%d size=%d failure=%v", err, j.gen, j.size, j.failure)
		}
		return err
	}
	rejected([]batchItem{{"ok", "ok"}, {"a", payload + "!"}}, "")
	rejected(items, meta+"!")
	const required = 2 * maxLineSize
	j.size = math.MaxInt64
	rejected(items, meta)
	j.size = maxFileSize - required + 1
	err = rejected(items, meta)
	for _, part := range []string{fmt.Sprint(j.size), fmt.Sprint(required), fmt.Sprint(maxFileSize), "new checkpoint path"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("capacity error %q missing %q", err, part)
		}
	}
	j.size = maxFileSize - required
	if err := j.PublishFinalWithMeta(items, map[string]string{"k": meta}); err != nil || j.size != maxFileSize || len(readFile(t, path)) != len(before)+required {
		t.Fatalf("exact limits: size=%d err=%v", j.size, err)
	}
}

func TestBatchRecoveryWithRetouchedCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	newJournalWith(t, path, "fp", "a", "b")
	appendRaw(t, path, `{"kind":"gen","gen":1}
{"kind":"ref","key":"a","gen":2}
{"key":"c","result":"v-c","gen":2}
`+orphanReport+"torn\n")
	got, _, status, err := ReadLatestWithStatus[string](path)
	if err != nil || !slices.Equal(got, []string{"v-a", "v-b"}) || !status.TornTail || status.Committed {
		t.Fatalf("last committed cache: %q %+v %v", got, status, err)
	}
	all, err := ReadAll[string](path)
	if err != nil || !slices.Equal(all, []string{"v-a", "v-b", "v-c"}) {
		t.Fatalf("full cache: %q %v", all, err)
	}
}

type invalidBatchResult int

func (invalidBatchResult) MarshalJSON() ([]byte, error) {
	return []byte(`"not an integer"`), nil
}

func TestBatchRejectsUnreadableResult(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal")
	j, err := Open[invalidBatchResult](path, "fp")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	before := readFile(t, path)
	err = j.PublishFinal([]struct {
		Key    string
		Result invalidBatchResult
	}{{"a", 1}})
	if err == nil || j.failure != nil || readFile(t, path) != before {
		t.Fatalf("unreadable report: err=%v failure=%v", err, j.failure)
	}
}
