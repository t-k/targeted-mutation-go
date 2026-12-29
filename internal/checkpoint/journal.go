// Package checkpoint stores completed campaign results in a durable JSONL journal.
package checkpoint

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	version     = 1
	maxFileSize = 128 << 20
	maxLineSize = 1 << 20
	maxTextSize = 4 << 10
	maxResults  = 1 << 18
)

var (
	ErrLocked      = errors.New("checkpoint is locked by another campaign")
	ErrFingerprint = errors.New("checkpoint fingerprint does not match this campaign")
	ErrCorrupt     = errors.New("invalid checkpoint")
)

type header struct {
	Version     int               `json:"version"`
	Fingerprint string            `json:"fingerprint"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

type record struct {
	Kind   string            `json:"kind,omitempty"`
	Key    string            `json:"key,omitempty"`
	Result json.RawMessage   `json:"result,omitempty"`
	Gen    int               `json:"gen,omitempty"`
	Meta   map[string]string `json:"meta,omitempty"`
}

type journalWriter interface {
	io.Writer
	io.Seeker
	Sync() error
}

// Journal owns an exclusive file lock until Close. Values must support a JSON
// round trip. Get returns independent values and can run concurrently with Put.
type Journal[T any] struct {
	mu              sync.RWMutex
	file            *os.File
	writer          journalWriter
	size            int64
	gen             int
	results         map[string]json.RawMessage
	recordGen       map[string]int
	invalidated     map[string]bool
	groups          groupIndex
	invalidationGen int
	failure         error
	tornTail        bool
}

// RecoveredTornTail reports whether opening the journal discarded an
// incomplete record or a damaged, uncommitted report batch.
func (j *Journal[T]) RecoveredTornTail() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.tornTail
}

func (r record) validInvalidation() bool {
	return validText(r.Key) && r.Gen > 0 && len(r.Result) == 0 && len(r.Meta) == 0
}

// Index proper colon-delimited ancestors. Exact keys already have a
// direct lookup in the result map. Removing a group also unlinks its
// members from every other ancestor, including after a replacement.
type groupIndex map[string]map[string]struct{}

func (g groupIndex) add(key string) {
	for i := range key {
		if key[i] == ':' {
			group := key[:i]
			if g[group] == nil {
				g[group] = make(map[string]struct{})
			}
			g[group][key] = struct{}{}
		}
	}
}

func (g groupIndex) discard(group string, remove func(string)) {
	drop := func(key string) {
		remove(key)
		for i := range key {
			if key[i] == ':' {
				members := g[key[:i]]
				delete(members, key)
				if len(members) == 0 {
					delete(g, key[:i])
				}
			}
		}
	}
	drop(group)
	for key := range g[group] {
		drop(key)
	}
}

func (r record) validReport() bool {
	return r.Kind == "report" && r.Gen > 0 && validText(r.Key) && len(r.Result) != 0 && len(r.Meta) == 0
}

type recordReader struct {
	reader     *bufio.Reader
	lastCommit int
	maxReport  int
	torn       bool
}

// next stops returning records at the first damaged line, but scans through
// EOF before allowing recovery. A later marker or cache record means the
// damage is part of the history and cannot be safely truncated.
func (s *recordReader) next(lineNumber int) (record, int64, error) {
	for {
		line, err := s.reader.ReadSlice('\n')
		oversized := len(line) > maxLineSize || err == bufio.ErrBufferFull
		for err == bufio.ErrBufferFull {
			// Drain the entire physical line without allocating for a large hole.
			_, err = s.reader.ReadSlice('\n')
		}
		if err != nil && err != io.EOF {
			return record{}, 0, err
		}
		if err == io.EOF && len(line) == 0 {
			return record{}, 0, io.EOF
		}
		var r record
		if oversized || decode(line, &r) != nil {
			s.torn = true
			continue
		}
		if s.torn && (!r.validReport() || r.Gen <= s.lastCommit) {
			return record{}, 0, fmt.Errorf("%w: damaged line %d precedes a record outside the uncommitted batch", ErrCorrupt, lineNumber)
		}
		if r.validReport() {
			s.maxReport = max(s.maxReport, r.Gen)
		}
		if err == io.EOF || r.Gen < 0 {
			// The newline is required even for a complete JSON value.
			s.torn = true
		}
		if s.torn {
			continue
		}
		if r.Kind == "gen" {
			s.lastCommit = max(s.lastCommit, r.Gen)
		}
		return r, int64(len(line)), nil
	}
}

// Open checks the file format and campaign fingerprint before restoring results.
// A result without a final newline is discarded after the complete history is
// validated. The parent directory must already exist.
func Open[T any](path, fingerprint string) (*Journal[T], error) {
	return OpenWithMetadata[T](path, fingerprint, nil)
}

// OpenWithMetadata behaves like Open and stores optional human-readable metadata
// in the header so fingerprint mismatches can report which inputs changed.
func OpenWithMetadata[T any](path, fingerprint string, metadata map[string]string) (*Journal[T], error) {
	if !validText(fingerprint) {
		return nil, errors.New("checkpoint fingerprint must be nonempty UTF-8 of at most 4096 bytes")
	}
	file, err := openLocked(path)
	if err != nil {
		return nil, err
	}
	journal := &Journal[T]{file: file, gen: 1, results: make(map[string]json.RawMessage), recordGen: make(map[string]int)}
	if err := journal.restore(fingerprint, metadata); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("checkpoint %s: %w", path, err)
	}
	return journal, nil
}

// OpenOrReset opens path under a single exclusive lock. If the existing header's
// fingerprint does not match, it truncates and reinitializes the journal under the
// same lock, returning reset=true.
func OpenOrReset[T any](path, fingerprint string) (*Journal[T], bool, error) {
	return OpenOrResetWithMetadata[T](path, fingerprint, nil)
}

// OpenOrResetWithMetadata behaves like OpenOrReset and records header metadata.
func OpenOrResetWithMetadata[T any](path, fingerprint string, metadata map[string]string) (*Journal[T], bool, error) {
	if !validText(fingerprint) {
		return nil, false, errors.New("checkpoint fingerprint must be nonempty UTF-8 of at most 4096 bytes")
	}
	file, err := openLocked(path)
	if err != nil {
		return nil, false, err
	}
	journal := &Journal[T]{file: file, gen: 1, results: make(map[string]json.RawMessage), recordGen: make(map[string]int)}
	if err := journal.restore(fingerprint, metadata); err != nil {
		if !errors.Is(err, ErrFingerprint) {
			_ = file.Close()
			return nil, false, fmt.Errorf("checkpoint %s: %w", path, err)
		}
		if err := file.Truncate(0); err != nil {
			_ = file.Close()
			return nil, false, fmt.Errorf("checkpoint %s: %w", path, err)
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			_ = file.Close()
			return nil, false, fmt.Errorf("checkpoint %s: %w", path, err)
		}
		journal = &Journal[T]{file: file, gen: 1, results: make(map[string]json.RawMessage), recordGen: make(map[string]int)}
		if err := journal.restore(fingerprint, metadata); err != nil {
			_ = file.Close()
			return nil, false, fmt.Errorf("checkpoint %s: %w", path, err)
		}
		return journal, true, nil
	}
	return journal, false, nil
}

func (j *Journal[T]) restore(fingerprint string, metadata map[string]string) error {
	j.writer = j.file
	j.groups = make(groupIndex)
	info, err := j.file.Stat()
	if err != nil {
		return err
	}
	if info.Size() > maxFileSize {
		return fmt.Errorf("%w: file exceeds %d bytes", ErrCorrupt, maxFileSize)
	}
	if info.Size() == 0 {
		data, err := json.Marshal(header{Version: version, Fingerprint: fingerprint, Metadata: metadata})
		if err != nil {
			return err
		}
		if err := j.persist(append(data, '\n')); err != nil {
			return err
		}
		return syncParent(j.file.Name())
	}

	reader := bufio.NewReaderSize(j.file, maxLineSize+1)
	first, err := reader.ReadSlice('\n')
	if err != nil || len(first) > maxLineSize {
		return fmt.Errorf("%w: incomplete or oversized header", ErrCorrupt)
	}
	var h header
	if err := decode(first, &h); err != nil || h.Version != version || !validText(h.Fingerprint) {
		return fmt.Errorf("%w: malformed or unsupported header", ErrCorrupt)
	}
	if h.Fingerprint != fingerprint {
		if diff := diffMetadata(h.Metadata, metadata); diff != "" {
			return fmt.Errorf("%w (%s)", ErrFingerprint, diff)
		}
		return ErrFingerprint
	}
	j.size = int64(len(first))
	records := recordReader{reader: reader}
	maxGen := 0
	batchStart := j.size
	batchGen := 0
	for lineNumber := 2; ; lineNumber++ {
		r, size, err := records.next(lineNumber)
		if err == io.EOF {
			j.gen = max(maxGen, records.maxReport) + 1
			if !records.torn {
				return nil
			}
			j.tornTail = true
			if batchGen > records.lastCommit {
				j.size = batchStart
			}
			if err := j.file.Truncate(j.size); err != nil {
				return err
			}
			return j.file.Sync()
		}
		if err != nil {
			return err
		}
		if r.Kind != "report" {
			batchGen = 0
		} else if r.Gen != batchGen {
			batchGen, batchStart = r.Gen, j.size
		}
		switch r.Kind {
		case "gen":
			if r.Gen <= 0 || r.Key != "" || len(r.Result) != 0 || !validMetaMap(r.Meta) {
				return fmt.Errorf("%w: malformed gen record on line %d", ErrCorrupt, lineNumber)
			}
			maxGen = max(maxGen, r.Gen)
		case "report":
			if !r.validReport() {
				return fmt.Errorf("%w: malformed report record on line %d", ErrCorrupt, lineNumber)
			}
			if _, err := decodeResult[T](r.Result); err != nil {
				return fmt.Errorf("%w: result type on line %d: %v", ErrCorrupt, lineNumber, err)
			}
		case "invalidate":
			if !r.validInvalidation() {
				return fmt.Errorf("%w: malformed invalidation on line %d", ErrCorrupt, lineNumber)
			}
			j.discard(r.Key)
			maxGen = max(maxGen, r.Gen)
		case "ref":
			if !validText(r.Key) || len(r.Result) != 0 || r.Gen <= 0 || len(r.Meta) != 0 {
				return fmt.Errorf("%w: malformed ref record on line %d", ErrCorrupt, lineNumber)
			}
			if _, exists := j.results[r.Key]; !exists {
				return fmt.Errorf("%w: ref for unknown key %q on line %d", ErrCorrupt, r.Key, lineNumber)
			}
			if r.Gen > j.recordGen[r.Key] {
				j.recordGen[r.Key] = r.Gen
			}
			maxGen = max(maxGen, r.Gen)
		case "":
			if !validText(r.Key) || len(r.Result) == 0 || len(r.Meta) != 0 {
				return fmt.Errorf("%w: malformed record on line %d", ErrCorrupt, lineNumber)
			}
			if _, err := decodeResult[T](r.Result); err != nil {
				return fmt.Errorf("%w: result type on line %d: %v", ErrCorrupt, lineNumber, err)
			}
			if previous, exists := j.results[r.Key]; exists {
				if !bytes.Equal(previous, r.Result) {
					return fmt.Errorf("%w: conflicting result for %q on line %d", ErrCorrupt, r.Key, lineNumber)
				}
			} else {
				if len(j.results) == maxResults {
					return fmt.Errorf("%w: more than %d results", ErrCorrupt, maxResults)
				}
				j.results[r.Key] = r.Result
				j.groups.add(r.Key)
			}
			if r.Gen > j.recordGen[r.Key] {
				j.recordGen[r.Key] = r.Gen
			}
			if r.Gen > maxGen {
				maxGen = r.Gen
			}
		default:
			return fmt.Errorf("%w: unknown record kind %q on line %d", ErrCorrupt, r.Kind, lineNumber)
		}
		j.size += size
	}
}

// ReadAll reads all completed records from an existing checkpoint journal
// without modifying or locking it. An incomplete trailing line without a
// terminating newline is ignored, matching Open's crash-recovery semantics.
func ReadAll[T any](path string) ([]T, error) {
	out, _, err := ReadAllWithMetadata[T](path)
	return out, err
}

// ReadAllWithMetadata behaves like ReadAll and also returns the header metadata
// recorded when the checkpoint journal was created.
func ReadAllWithMetadata[T any](path string) ([]T, map[string]string, error) {
	return readWithMetadata[T](path, false)
}

// ReadLatestWithMetadata reads completed records belonging to the latest run
// generation recorded in an existing checkpoint journal. Legacy journals without
// generation tags (gen == 0) return all records.
func ReadLatestWithMetadata[T any](path string) ([]T, map[string]string, error) {
	return readWithMetadata[T](path, true)
}

// LatestStatus describes the latest generation returned by ReadLatestWithStatus.
type LatestStatus struct {
	// Committed is true when the latest generation ended with a generation
	// marker, i.e. the run that wrote it finished. An interrupted run never
	// writes the marker, so its records are a partial view of the campaign.
	Committed bool
	// TornTail is true when the journal ends with an incomplete or malformed
	// record (an interrupted write).
	TornTail bool
}

// ReadLatestWithStatus behaves like ReadLatestWithMetadata and also reports
// whether the latest generation was committed.
func ReadLatestWithStatus[T any](path string) ([]T, map[string]string, LatestStatus, error) {
	var status LatestStatus
	out, meta, err := readWithMetadataStatus[T](path, true, &status)
	return out, meta, status, err
}

func readWithMetadata[T any](path string, latestOnly bool) ([]T, map[string]string, error) {
	return readWithMetadataStatus[T](path, latestOnly, nil)
}

func readWithMetadataStatus[T any](path string, latestOnly bool, status *LatestStatus) ([]T, map[string]string, error) {
	file, err := openReadOnly(path)
	if err != nil {
		return nil, nil, fmt.Errorf("checkpoint %s: %w", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("checkpoint %s: %w", path, err)
	}
	if info.Size() == 0 {
		return nil, nil, fmt.Errorf("checkpoint %s: %w: empty file", path, ErrCorrupt)
	}
	if info.Size() > maxFileSize {
		return nil, nil, fmt.Errorf("checkpoint %s: %w: file exceeds %d bytes", path, ErrCorrupt, maxFileSize)
	}
	reader := bufio.NewReaderSize(file, maxLineSize+1)
	first, err := reader.ReadSlice('\n')
	if err != nil || len(first) > maxLineSize {
		return nil, nil, fmt.Errorf("checkpoint %s: %w: incomplete or oversized header", path, ErrCorrupt)
	}
	var h header
	if err := decode(first, &h); err != nil || h.Version != version || !validText(h.Fingerprint) {
		return nil, nil, fmt.Errorf("checkpoint %s: %w: malformed or unsupported header", path, ErrCorrupt)
	}
	seen := make(map[string]json.RawMessage)
	var keyOrder []string
	groups := make(groupIndex)
	var lastInvalidation int
	type reportEntry struct {
		key  string
		data json.RawMessage
		gen  int
	}
	var reportEntries []reportEntry
	records := recordReader{reader: reader}
	// A newer ref must not hide a key from the last committed cache if
	// the subsequent publish tears before writing its marker.
	type keyGeneration struct{ latest, committed, index int }
	keyGens := make(map[string]keyGeneration)
	trackKey := func(key string, gen int) {
		g := keyGens[key]
		if g.latest == records.lastCommit {
			g.committed = g.latest
		}
		g.latest = max(g.latest, gen)
		keyGens[key] = g
	}
	genMeta := make(map[int]map[string]string)
	maxGen := 0
	for lineNumber := 2; ; lineNumber++ {
		r, _, err := records.next(lineNumber)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("checkpoint %s: %w", path, err)
		}
		switch r.Kind {
		case "gen":
			if r.Gen <= 0 || r.Key != "" || len(r.Result) != 0 || !validMetaMap(r.Meta) {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: malformed gen record on line %d", path, ErrCorrupt, lineNumber)
			}
			genMeta[r.Gen] = r.Meta
			maxGen = max(maxGen, r.Gen)
		case "report":
			if !r.validReport() {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: malformed report record on line %d", path, ErrCorrupt, lineNumber)
			}
			if _, err := decodeResult[T](r.Result); err != nil {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: result type on line %d: %v", path, ErrCorrupt, lineNumber, err)
			}
			reportEntries = append(reportEntries, reportEntry{key: r.Key, data: r.Result, gen: r.Gen})
		case "invalidate":
			if !r.validInvalidation() {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: malformed invalidation on line %d", path, ErrCorrupt, lineNumber)
			}
			groups.discard(r.Key, func(key string) {
				if g, ok := keyGens[key]; ok {
					keyOrder[g.index] = "" // Preserve the order of surviving keys.
					delete(keyGens, key)
					delete(seen, key)
				}
			})
			lastInvalidation = max(lastInvalidation, r.Gen)
			maxGen = max(maxGen, r.Gen)
		case "ref":
			if !validText(r.Key) || len(r.Result) != 0 || r.Gen <= 0 || len(r.Meta) != 0 {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: malformed ref record on line %d", path, ErrCorrupt, lineNumber)
			}
			if _, exists := seen[r.Key]; !exists {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: ref for unknown key %q on line %d", path, ErrCorrupt, r.Key, lineNumber)
			}
			trackKey(r.Key, r.Gen)
			maxGen = max(maxGen, r.Gen)
		case "":
			if !validText(r.Key) || len(r.Result) == 0 || len(r.Meta) != 0 {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: malformed record on line %d", path, ErrCorrupt, lineNumber)
			}
			if _, err := decodeResult[T](r.Result); err != nil {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: result type on line %d: %v", path, ErrCorrupt, lineNumber, err)
			}
			if previous, exists := seen[r.Key]; exists {
				if !bytes.Equal(previous, r.Result) {
					return nil, nil, fmt.Errorf("checkpoint %s: %w: conflicting result for %q on line %d", path, ErrCorrupt, r.Key, lineNumber)
				}
			} else {
				if len(seen) == maxResults {
					return nil, nil, fmt.Errorf("checkpoint %s: %w: more than %d results", path, ErrCorrupt, maxResults)
				}
				seen[r.Key] = r.Result
				groups.add(r.Key)
				keyGens[r.Key] = keyGeneration{index: len(keyOrder)}
				keyOrder = append(keyOrder, r.Key)
			}
			trackKey(r.Key, r.Gen)
			if r.Gen > maxGen {
				maxGen = r.Gen
			}
		default:
			return nil, nil, fmt.Errorf("checkpoint %s: %w: unknown record kind %q on line %d", path, ErrCorrupt, r.Kind, lineNumber)
		}
	}
	if status != nil {
		// Even a complete report line without its marker is an interrupted publish.
		status.TornTail = records.torn
		status.Committed = maxGen > 0 && records.lastCommit == maxGen && !records.torn && records.maxReport <= maxGen
	}
	// An audit may have discarded the last current ref just before a crash.
	// Fall back for display only, after computing the latest completion status.
	if lastInvalidation == maxGen && records.lastCommit > 0 && maxGen > records.lastCommit {
		hasCurrent := false
		for _, g := range keyGens {
			if g.latest == maxGen {
				hasCurrent = true
				break
			}
		}
		if !hasCurrent {
			maxGen = records.lastCommit
		}
	}
	if records.torn && records.lastCommit > 0 {
		maxGen = records.lastCommit
	}
	outMeta := maps.Clone(h.Metadata)
	if latestOnly {
		for k, v := range genMeta[maxGen] {
			if outMeta == nil {
				outMeta = make(map[string]string)
			}
			outMeta[k] = v
		}
	}
	var out []T
	if latestOnly && maxGen > 0 && records.lastCommit == maxGen {
		seenReport := make(map[string]bool)
		for _, re := range reportEntries {
			if re.gen != maxGen || seenReport[re.key] {
				continue
			}
			seenReport[re.key] = true
			val, err := decodeResult[T](re.data)
			if err != nil {
				return nil, nil, fmt.Errorf("checkpoint %s: %w: %v", path, ErrCorrupt, err)
			}
			out = append(out, val)
		}
		if len(out) > 0 {
			return out, outMeta, nil
		}
	}
	for _, key := range keyOrder {
		if key == "" {
			continue
		}
		if g := keyGens[key]; latestOnly && g.latest != maxGen && g.committed != maxGen {
			continue
		}
		val, err := decodeResult[T](seen[key])
		if err != nil {
			return nil, nil, fmt.Errorf("checkpoint %s: %w: %v", path, ErrCorrupt, err)
		}
		out = append(out, val)
	}
	return out, outMeta, nil
}

func validText(value string) bool {
	return len(value) > 0 && len(value) <= maxTextSize && utf8.ValidString(value)
}

func diffMetadata(prev, curr map[string]string) string {
	if len(prev) == 0 || len(curr) == 0 {
		return ""
	}
	keys := make([]string, 0, len(prev)+len(curr))
	seen := make(map[string]bool, len(prev)+len(curr))
	for k := range prev {
		seen[k] = true
		keys = append(keys, k)
	}
	for k := range curr {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var diffs []string
	for _, k := range keys {
		pv, cv := prev[k], curr[k]
		if pv == cv {
			continue
		}
		switch {
		case k == FileDigestsKey: // files_hash reports the names.
		case k == "files_hash":
			diffs = append(diffs, "files changed"+describeChangedFiles(prev[FileDigestsKey], curr[FileDigestsKey]))
		case strings.HasSuffix(k, "_hash"):
			diffs = append(diffs, strings.TrimSuffix(k, "_hash")+" changed")
		default:
			diffs = append(diffs, fmt.Sprintf("%s: %s -> %s", k, pv, cv))
		}
	}
	if len(diffs) == 0 {
		return ""
	}
	return "changed: " + strings.Join(diffs, ", ")
}

func decode(data []byte, destination any) error {
	if !utf8.Valid(data) || !json.Valid(data) {
		return errors.New("invalid JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(destination)
}

func decodeResult[T any](data []byte) (T, error) {
	var result T
	err := json.Unmarshal(data, &result)
	return result, err
}

func syncParent(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// Invalidated reports whether a group ever lost its original verdict. Later
// results for the group must still use the independent evaluation path.
func (j *Journal[T]) Invalidated(key string) bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.invalidated[key]
}

func (j *Journal[T]) discard(key string) {
	if j.invalidated == nil {
		j.invalidated = make(map[string]bool)
	}
	j.invalidated[key] = true
	j.groups.discard(key, func(k string) {
		delete(j.results, k)
		delete(j.recordGen, k)
	})
}

// Invalidate durably drops key and its colon-delimited descendants. A later
// Put can replace the rejected result without rewriting a published report.
func (j *Journal[T]) Invalidate(key string) error {
	if !validText(key) {
		return errors.New("invalid checkpoint invalidation key")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return os.ErrClosed
	}
	if j.failure != nil {
		return j.failure
	}
	if _, exact := j.results[key]; j.invalidated[key] && !exact && len(j.groups[key]) == 0 {
		return nil
	}
	line, err := json.Marshal(record{Kind: "invalidate", Key: key, Gen: j.gen})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if j.size+int64(len(line)) > maxFileSize {
		return errors.New("checkpoint capacity exceeded")
	}
	if err := j.persist(line); err != nil {
		j.failure = fmt.Errorf("persist checkpoint invalidation: %w", err)
		return j.failure
	}
	j.discard(key)
	j.invalidationGen = j.gen
	return nil
}

// Get returns a fresh decoding of a completed result.
func (j *Journal[T]) Get(key string) (T, bool) {
	j.mu.RLock()
	data, found := j.results[key]
	j.mu.RUnlock()
	if !found {
		var zero T
		return zero, false
	}
	// Custom JSON decoders must never receive the journal's shared snapshot.
	result, err := decodeResult[T](bytes.Clone(data))
	return result, err == nil
}

// Put persists a result before publishing it. Repeating an identical JSON value
// is idempotent. A conflicting value for the same key is an error.
func (j *Journal[T]) Put(key string, result T) error {
	if !validText(key) {
		return errors.New("checkpoint key must be nonempty UTF-8 of at most 4096 bytes")
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode checkpoint result: %w", err)
	}
	if len(data) >= maxLineSize {
		return fmt.Errorf("checkpoint record exceeds %d bytes", maxLineSize)
	}
	if _, err := decodeResult[T](bytes.Clone(data)); err != nil {
		return fmt.Errorf("decode checkpoint result: %w", err)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return os.ErrClosed
	}
	if j.failure != nil {
		return j.failure
	}
	line, err := json.Marshal(record{Key: key, Result: data, Gen: j.gen})
	if err != nil {
		return fmt.Errorf("encode checkpoint record: %w", err)
	}
	line = append(line, '\n')
	if len(line) > maxLineSize {
		return fmt.Errorf("checkpoint record exceeds %d bytes", maxLineSize)
	}
	if previous, exists := j.results[key]; exists {
		if !bytes.Equal(previous, data) {
			return fmt.Errorf("checkpoint has a conflicting result for %q", key)
		}
		if j.recordGen[key] >= j.gen {
			return nil
		}
		refLine, err := json.Marshal(record{Kind: "ref", Key: key, Gen: j.gen})
		if err != nil {
			return fmt.Errorf("encode checkpoint ref: %w", err)
		}
		refLine = append(refLine, '\n')
		if len(refLine) > maxLineSize || j.size+int64(len(refLine)) > maxFileSize {
			return errors.New("checkpoint capacity exceeded")
		}
		if err := j.persist(refLine); err != nil {
			j.failure = fmt.Errorf("persist checkpoint ref: %w", err)
			return j.failure
		}
		j.recordGen[key] = j.gen
		return nil
	}
	if len(j.results) == maxResults || j.size+int64(len(line)) > maxFileSize {
		return errors.New("checkpoint capacity exceeded")
	}
	if err := j.persist(line); err != nil {
		// Continuing after an ambiguous write could turn a torn tail into a bad record.
		j.failure = fmt.Errorf("persist checkpoint result: %w", err)
		return j.failure
	}
	j.results[key] = data
	j.groups.add(key)
	j.recordGen[key] = j.gen
	return nil
}

// Touch records a compact reference that an already-cached key belongs to the
// current run generation without duplicating the result payload.
func (j *Journal[T]) Touch(key string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return os.ErrClosed
	}
	if j.failure != nil {
		return j.failure
	}
	if _, exists := j.results[key]; !exists || j.recordGen[key] >= j.gen {
		return nil
	}
	line, err := json.Marshal(record{Kind: "ref", Key: key, Gen: j.gen})
	if err != nil {
		return fmt.Errorf("encode checkpoint ref: %w", err)
	}
	line = append(line, '\n')
	if len(line) > maxLineSize || j.size+int64(len(line)) > maxFileSize {
		return errors.New("checkpoint capacity exceeded")
	}
	if err := j.persist(line); err != nil {
		j.failure = fmt.Errorf("persist checkpoint ref: %w", err)
		return j.failure
	}
	j.recordGen[key] = j.gen
	return nil
}

// OnlyEarlierRuns reports whether the journal holds the work of earlier runs but
// no verdict of the current one. A generation marker would then hide what
// --report-only shows of those runs.
func (j *Journal[T]) OnlyEarlierRuns() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	if j.invalidationGen == j.gen {
		return false
	}
	if j.gen == 1 && len(j.results) == 0 {
		return false // a new journal
	}
	for _, gen := range j.recordGen {
		if gen >= j.gen {
			return false
		}
	}
	return true
}

func validMetaMap(meta map[string]string) bool {
	for k, v := range meta {
		if !validText(k) || !utf8.ValidString(v) {
			return false
		}
	}
	return true
}

func encodeGenLine(gen int, meta map[string]string) ([]byte, error) {
	if !validMetaMap(meta) {
		return nil, errors.New("checkpoint meta must have nonempty UTF-8 keys (<= 4096 bytes) and valid UTF-8 values")
	}
	line, err := json.Marshal(record{Kind: "gen", Gen: gen, Meta: meta})
	if err != nil {
		return nil, fmt.Errorf("encode checkpoint generation: %w", err)
	}
	line = append(line, '\n')
	if len(line) > maxLineSize {
		return nil, fmt.Errorf("checkpoint record exceeds %d bytes", maxLineSize)
	}
	return line, nil
}

// MarkGeneration persists a generation marker so even a run with 0 findings
// (e.g., no-tests or no-sites) becomes the latest generation for --report-only.
func (j *Journal[T]) MarkGeneration() error {
	return j.MarkGenerationWithMeta(nil)
}

// MarkGenerationWithMeta behaves like MarkGeneration and atomically records optional
// generation-scoped metadata on the generation commit line.
func (j *Journal[T]) MarkGenerationWithMeta(meta map[string]string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return os.ErrClosed
	}
	if j.failure != nil {
		return j.failure
	}
	line, err := encodeGenLine(j.gen, meta)
	if err != nil {
		return err
	}
	if j.size+int64(len(line)) > maxFileSize {
		return errors.New("checkpoint capacity exceeded")
	}
	if err := j.persist(line); err != nil {
		j.failure = fmt.Errorf("persist checkpoint generation: %w", err)
		return j.failure
	}
	return nil
}

// PublishFinal advances to a new final-report generation and persists the exact
// set of findings for --report-only without modifying the resume cache map.
func (j *Journal[T]) PublishFinal(items []struct {
	Key    string
	Result T
}) error {
	return j.PublishFinalWithMeta(items, nil)
}

// PublishFinalWithMeta behaves like PublishFinal and writes the generation commit
// marker (including optional metadata) last so readers only observe a complete
// final generation.
func (j *Journal[T]) PublishFinalWithMeta(items []struct {
	Key    string
	Result T
}, meta map[string]string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return os.ErrClosed
	}
	if j.failure != nil {
		return j.failure
	}
	finalGen := j.gen + 1
	genLine, err := encodeGenLine(finalGen, meta)
	if err != nil {
		return err
	}
	var reportLines [][]byte
	required := int64(len(genLine))
	remaining := maxFileSize - j.size
	longest := 0
	for _, item := range items {
		if !validText(item.Key) {
			return errors.New("checkpoint key must be nonempty UTF-8 of at most 4096 bytes")
		}
		data, err := json.Marshal(item.Result)
		if err != nil {
			return fmt.Errorf("encode checkpoint report item: %w", err)
		}
		line, err := json.Marshal(record{Kind: "report", Key: item.Key, Result: data, Gen: finalGen})
		if err != nil {
			return fmt.Errorf("encode checkpoint report record: %w", err)
		}
		line = append(line, '\n')
		if len(line) > maxLineSize {
			return fmt.Errorf("checkpoint record exceeds %d bytes", maxLineSize)
		}
		if _, err := decodeResult[T](data); err != nil {
			return fmt.Errorf("decode checkpoint report item: %w", err)
		}
		if required > math.MaxInt64-int64(len(line)) {
			return fmt.Errorf("checkpoint capacity exceeded: current size %d bytes, required more than %d additional bytes, maximum %d bytes; use a new checkpoint path", j.size, math.MaxInt64, maxFileSize)
		}
		required += int64(len(line))
		if required <= remaining {
			reportLines = append(reportLines, line)
			longest = max(longest, len(line))
		}
	}
	if required > remaining {
		return fmt.Errorf("checkpoint capacity exceeded: current size %d bytes, required %d additional bytes, maximum %d bytes; use a new checkpoint path", j.size, required, maxFileSize)
	}
	if len(reportLines) > 0 {
		if err := persistReports(j.writer, reportLines, longest); err != nil {
			j.failure = fmt.Errorf("persist checkpoint final report: %w", err)
			return j.failure
		}
		j.size += required - int64(len(genLine))
	}
	// Never issue the commit marker until every report is durable.
	if err := j.persist(genLine); err != nil {
		j.failure = fmt.Errorf("persist checkpoint final generation: %w", err)
		return j.failure
	}
	j.gen = finalGen
	return nil
}

func persistReports(w journalWriter, lines [][]byte, longest int) error {
	if _, err := w.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	// Keep even the longest line on the buffered path. Flush detects a
	// stalled writer, while bufio's direct large-write path can retry forever.
	buf := bufio.NewWriterSize(w, max(32<<10, longest))
	for _, line := range lines {
		if err := writeFull(buf, line); err != nil {
			return err
		}
	}
	if err := buf.Flush(); err != nil {
		return err
	}
	return w.Sync()
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(data) {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func (j *Journal[T]) persist(line []byte) error {
	if _, err := j.writer.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if err := writeFull(j.writer, line); err != nil {
		return err
	}
	if err := j.writer.Sync(); err != nil {
		return err
	}
	j.size += int64(len(line))
	return nil
}

// Close releases the exclusive lock and discards the in-memory index.
func (j *Journal[T]) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return nil
	}
	err := j.file.Close()
	j.file = nil
	j.writer = nil
	j.results = nil
	j.groups = nil
	return err
}
