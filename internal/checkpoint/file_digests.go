package checkpoint

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FileDigestsKey is the header metadata that lets a mismatch name the changed
// files. The suffix makes versions that do not know the key print only its name.
const FileDigestsKey = "file_digests_hash"

const (
	// Two bytes are enough to notice a change, and too few to confirm a guess
	// about the contents of a file from a copied journal.
	fileDigestLength = 4
	// The header is a single line of at most maxLineSize. JSON can need six
	// bytes for one.
	maxFileDigests    = maxLineSize / 8
	maxNamedFiles     = 5
	digestsTruncation = "+"
)

// EncodeFileDigests returns one "digest path" line per file, sorted by path. It
// cuts long lists, and then ends with a line that marks the cut.
func EncodeFileDigests(files map[string]string) string {
	var out strings.Builder
	for _, path := range slices.Sorted(maps.Keys(files)) {
		sum := files[path]
		if len(sum) < fileDigestLength || !utf8.ValidString(path) || strings.ContainsFunc(path, unicode.IsControl) {
			continue
		}
		if out.Len()+fileDigestLength+len(path)+2 > maxFileDigests {
			out.WriteString(digestsTruncation)
			break
		}
		out.WriteString(sum[:fileDigestLength] + " " + path + "\n")
	}
	return out.String()
}

// decodeFileDigests also returns the last path of a list that was cut.
func decodeFileDigests(encoded string) (files map[string]string, limit string) {
	files = make(map[string]string)
	last := ""
	for line := range strings.Lines(encoded) {
		if line == digestsTruncation {
			return files, last
		}
		if sum, path, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " "); ok {
			files[path], last = sum, path
		}
	}
	return files, ""
}

// describeChangedFiles names files that differ between two encoded lists, or
// returns "" when the lists do not tell.
func describeChangedFiles(prev, curr string) string {
	if prev == "" || curr == "" {
		return ""
	}
	before, beforeLimit := decodeFileDigests(prev)
	after, afterLimit := decodeFileDigests(curr)
	known := func(path string) bool { // Beyond a cut, a missing path means nothing.
		return (beforeLimit == "" || path <= beforeLimit) && (afterLimit == "" || path <= afterLimit)
	}
	var changed []string
	for path, sum := range before {
		if now, ok := after[path]; !ok && known(path) {
			changed = append(changed, path+" removed")
		} else if ok && now != sum {
			changed = append(changed, path+" modified")
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok && known(path) {
			changed = append(changed, path+" added")
		}
	}
	if len(changed) == 0 {
		return ""
	}
	slices.Sort(changed)
	more := ""
	if len(changed) > maxNamedFiles {
		more = fmt.Sprintf(", +%d more", len(changed)-maxNamedFiles)
		changed = changed[:maxNamedFiles]
	}
	return " (" + strings.Join(changed, ", ") + more + ")"
}
