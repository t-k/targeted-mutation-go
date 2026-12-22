package checkpoint

import (
	"fmt"
	"strings"
	"testing"
)

func TestDescribeChangedFiles(t *testing.T) {
	files := func(entries ...string) map[string]string {
		out := make(map[string]string)
		for _, entry := range entries {
			path, sum, _ := strings.Cut(entry, "=")
			out[path] = sum + "0000"
		}
		return out
	}
	base := files("a.go=1", "b c.go=2", "d.txt=3")
	for name, tc := range map[string]struct {
		prev, curr map[string]string
		want       string
	}{
		"same":    {base, base, ""},
		"changed": {base, files("a.go=9", "b c.go=2", "e.txt=4"), " (a.go modified, d.txt removed, e.txt added)"},
		"many": {files("x=1"), files("a=1", "b=1", "c=1", "d=1", "e=1", "f=1", "x=1"),
			" (a added, b added, c added, d added, e added, +1 more)"},
		"control characters are left out": {files("x=1"), files("x=1", "a\nb=1", "\xff=1"), ""},
		"old journal":                     {nil, base, ""},
	} {
		if got := describeChangedFiles(EncodeFileDigests(tc.prev), EncodeFileDigests(tc.curr)); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// Adding a file moves the cut of a long list, which must not make the files
// after it look removed.
func TestFileDigestsOfLargeProjects(t *testing.T) {
	files := make(map[string]string)
	for i := range 5000 {
		files[fmt.Sprintf("internal/generated/fixture/case-%05d.txt", i)] = "0000"
	}
	before := EncodeFileDigests(files)
	if len(before) > maxFileDigests+len(digestsTruncation) || !strings.HasSuffix(before, digestsTruncation) {
		t.Fatalf("the list was not cut: %d bytes", len(before))
	}
	files["added.txt"] = "1111"
	if got, want := describeChangedFiles(before, EncodeFileDigests(files)), " (added.txt added)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestMismatchNamesFilesOnce(t *testing.T) {
	meta := func(hash, sum string) map[string]string {
		return map[string]string{"files_hash": hash, FileDigestsKey: EncodeFileDigests(map[string]string{"a.go": sum})}
	}
	if got, want := diffMetadata(meta("1", "aaaa"), meta("2", "bbbb")), "changed: files changed (a.go modified)"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := diffMetadata(map[string]string{"files_hash": "1"}, meta("2", "bbbb")), "changed: files changed"; got != want {
		t.Errorf("older journal: got %q, want %q", got, want)
	}
}
