package reporting

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

const baselineSchema = 1

// BaselineEntry describes one accepted gap in a baseline snapshot.
type BaselineEntry struct {
	ID         string `json:"id"`
	File       string `json:"file,omitempty"`
	Line       int    `json:"line,omitempty"`
	Rule       string `json:"rule,omitempty"`
	Expression string `json:"expression,omitempty"`
	Mutation   string `json:"mutation,omitempty"`
	Reason     string `json:"reason"`
}

// Baseline holds the stable IDs (and optional human reasons) of previously accepted gaps.
type Baseline struct {
	ids     map[string]struct{}
	reasons map[string]string
	entries map[string]BaselineEntry
}

type baselineDocument struct {
	Schema int             `json:"schema"`
	IDs    []BaselineEntry `json:"ids"`
}

// WriteBaselineOptions controls how WriteBaselineWithOptions updates an existing file.
type WriteBaselineOptions struct {
	Scoped         bool
	ComparisonOnly bool
	Dir            string
}

// WriteBaselineResult summarizes the baseline snapshot written to disk.
type WriteBaselineResult struct {
	Count     int
	Preserved int
	Removed   int
}

// BaselineMatch describes the outcome of checking a finding against a Baseline.
type BaselineMatch struct {
	Suppressed bool
	Mismatched bool
	MatchedID  string
	Reason     string
	Detail     string
}

// Check evaluates whether a finding matches an entry in the baseline.
// When an entry matches by ID, any recorded metadata (file, rule, expression,
// mutation) must also agree with the finding; otherwise the finding is NOT
// suppressed and Mismatched is set to true so callers can warn.
func (b Baseline) Check(finding campaign.Finding, id func(campaign.Finding) string) BaselineMatch {
	if !IsGap(finding.Status) {
		return BaselineMatch{}
	}
	if primaryID := findingID(finding, id); primaryID != "" {
		if entry, known := b.entries[primaryID]; known {
			if ok, detail := matchBaselineEntry(entry, finding); ok {
				return BaselineMatch{Suppressed: true, MatchedID: primaryID, Reason: entry.Reason}
			} else {
				return BaselineMatch{Mismatched: true, MatchedID: primaryID, Detail: detail}
			}
		}
	}
	if finding.LegacyID != "" {
		if entry, known := b.entries[finding.LegacyID]; known {
			if ok, detail := matchBaselineEntry(entry, finding); ok {
				return BaselineMatch{Suppressed: true, MatchedID: finding.LegacyID, Reason: entry.Reason}
			} else {
				return BaselineMatch{Mismatched: true, MatchedID: finding.LegacyID, Detail: detail}
			}
		}
	}
	return BaselineMatch{}
}

// Suppresses reports whether a known gap may be hidden without hiding errors.
func (b Baseline) Suppresses(finding campaign.Finding, id func(campaign.Finding) string) bool {
	return b.Check(finding, id).Suppressed
}

func matchBaselineEntry(entry BaselineEntry, finding campaign.Finding) (bool, string) {
	if !matchBaselineFile(entry.File, finding.File, finding.IdentityFile) {
		return false, fmt.Sprintf("file mismatch (baseline %q != finding %q)", entry.File, finding.File)
	}
	if entry.Rule != "" && entry.Rule != finding.Rule {
		return false, fmt.Sprintf("rule mismatch (baseline %q != finding %q)", entry.Rule, finding.Rule)
	}
	if entry.Expression != "" && normalizeCodeWhitespace(entry.Expression) != normalizeCodeWhitespace(finding.Expression) {
		return false, fmt.Sprintf("expression mismatch (baseline %q != finding %q)", entry.Expression, finding.Expression)
	}
	if entry.Mutation != "" && normalizeCodeWhitespace(entry.Mutation) != normalizeCodeWhitespace(finding.Mutation) {
		return false, fmt.Sprintf("mutation mismatch (baseline %q != finding %q)", entry.Mutation, finding.Mutation)
	}
	return true, ""
}

func normalizeBaselinePath(p string) string {
	return path.Clean(strings.ReplaceAll(p, "\\", "/"))
}

func matchBaselineFile(entryFile, findingFile, identityFile string) bool {
	if entryFile == "" {
		return true
	}
	entryPath := normalizeBaselinePath(entryFile)
	findingPath := normalizeBaselinePath(findingFile)
	if entryPath == findingPath {
		return true
	}
	idPath := findingPath
	if identityFile != "" {
		idPath = normalizeBaselinePath(identityFile)
		if entryPath == idPath {
			return true
		}
	}
	normEntry := stripLeadingParentDirs(entryPath)
	normFinding := stripLeadingParentDirs(findingPath)
	if isPathBoundarySuffix(idPath, normEntry) && isPathBoundarySuffix(idPath, normFinding) {
		return true
	}
	return false
}

func stripLeadingParentDirs(p string) string {
	for strings.HasPrefix(p, "../") {
		p = strings.TrimPrefix(p, "../")
	}
	return p
}

func isPathBoundarySuffix(full, suffix string) bool {
	if full == suffix {
		return true
	}
	return suffix != "" && strings.HasSuffix(full, "/"+suffix)
}

// normalizeCodeWhitespace collapses runs of ASCII whitespace outside Go string
// and rune literals to a single space while preserving whitespace inside quotes.
func normalizeCodeWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	wrote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"', '\'':
			if inSpace && wrote {
				b.WriteByte(' ')
			}
			inSpace = false
			quote := c
			b.WriteByte(c)
			wrote = true
			for i++; i < len(s); i++ {
				ch := s[i]
				b.WriteByte(ch)
				if ch == '\\' && i+1 < len(s) {
					i++
					b.WriteByte(s[i])
					continue
				}
				if ch == quote {
					break
				}
			}
		case '`':
			if inSpace && wrote {
				b.WriteByte(' ')
			}
			inSpace = false
			b.WriteByte(c)
			wrote = true
			for i++; i < len(s); i++ {
				ch := s[i]
				b.WriteByte(ch)
				if ch == '`' {
					break
				}
			}
		case ' ', '\t', '\n', '\r':
			inSpace = true
		default:
			if inSpace && wrote {
				b.WriteByte(' ')
			}
			inSpace = false
			b.WriteByte(c)
			wrote = true
		}
	}
	return b.String()
}

// Reason returns the recorded reason for a baseline ID, if any.
func (b Baseline) Reason(id string) string {
	return b.reasons[id]
}

// ReadBaseline loads a versioned stable-ID snapshot.
// Elements of "ids" may be either plain strings (legacy format) or rich objects with an "id" field.
func ReadBaseline(path string) (Baseline, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Baseline{}, err
	}
	var raw struct {
		Schema int               `json:"schema"`
		IDs    []json.RawMessage `json:"ids"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&raw); err != nil {
		return Baseline{}, fmt.Errorf("baseline %q: %w", path, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Baseline{}, fmt.Errorf("baseline %q: trailing JSON data", path)
	}
	if raw.Schema != baselineSchema {
		return Baseline{}, fmt.Errorf("baseline %q has unsupported schema %d", path, raw.Schema)
	}
	if raw.IDs == nil {
		return Baseline{}, fmt.Errorf("baseline %q is missing an ids array", path)
	}
	known := Baseline{
		ids:     make(map[string]struct{}, len(raw.IDs)),
		reasons: make(map[string]string),
		entries: make(map[string]BaselineEntry, len(raw.IDs)),
	}
	for _, elem := range raw.IDs {
		trimmed := bytes.TrimSpace(elem)
		if len(trimmed) == 0 {
			return Baseline{}, fmt.Errorf("baseline %q contains an empty entry", path)
		}
		switch trimmed[0] {
		case '"':
			var id string
			if err := json.Unmarshal(trimmed, &id); err != nil {
				return Baseline{}, fmt.Errorf("baseline %q: %w", path, err)
			}
			if strings.TrimSpace(id) == "" {
				return Baseline{}, fmt.Errorf("baseline %q contains an empty ID", path)
			}
			known.ids[id] = struct{}{}
			if _, exists := known.entries[id]; !exists {
				known.entries[id] = BaselineEntry{ID: id}
			}
		case '{':
			var entry BaselineEntry
			entryDec := json.NewDecoder(bytes.NewReader(trimmed))
			entryDec.DisallowUnknownFields()
			if err := entryDec.Decode(&entry); err != nil {
				return Baseline{}, fmt.Errorf("baseline %q: %w", path, err)
			}
			if strings.TrimSpace(entry.ID) == "" {
				return Baseline{}, fmt.Errorf("baseline %q contains an empty ID", path)
			}
			known.ids[entry.ID] = struct{}{}
			if entry.Reason != "" {
				known.reasons[entry.ID] = entry.Reason
			}
			known.entries[entry.ID] = entry
		default:
			return Baseline{}, fmt.Errorf("baseline %q: unsupported ids element %s", path, string(trimmed))
		}
	}
	return known, nil
}

// WriteBaseline saves one complete set of known gaps in stable ID order.
func WriteBaseline(path string, report campaign.Report, id func(campaign.Finding) string) error {
	_, err := WriteBaselineCount(path, report, id)
	return err
}

// WriteBaselineCount saves one complete set of known gaps in stable ID order,
// preserving existing reasons from path when present, and returns the number of unique IDs written.
func WriteBaselineCount(path string, report campaign.Report, id func(campaign.Finding) string) (int, error) {
	res, err := WriteBaselineWithOptions(path, report, id, WriteBaselineOptions{})
	return res.Count, err
}

// WriteBaselineWithOptions saves known gaps in stable ID order. When writing over
// an existing non-empty baseline, it refuses to wipe entries from an unevaluated
// (no-sites / no-tests) run, and in Scoped mode preserves out-of-scope entries
// (along with their human reasons) that were not evaluated in this run.
func WriteBaselineWithOptions(path string, report campaign.Report, id func(campaign.Finding) string, opts WriteBaselineOptions) (WriteBaselineResult, error) {
	var prev Baseline
	var hasPrev bool
	if loaded, err := ReadBaseline(path); err == nil {
		prev = loaded
		hasPrev = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return WriteBaselineResult{}, fmt.Errorf("read existing baseline before rewrite: %w", err)
	}
	if hasPrev && len(prev.ids) > 0 && (report.Evaluation == "no-sites" || report.Evaluation == "no-tests") {
		return WriteBaselineResult{}, fmt.Errorf("refusing to overwrite existing baseline %q (%d entries) from an unevaluated (%s) run",
			path, len(prev.ids), report.Evaluation)
	}
	byID := make(map[string]BaselineEntry)
	preserved := 0
	if hasPrev {
		for prevID, entry := range prev.entries {
			if report.EvaluatedIDs[prevID] {
				continue
			}
			preserve := opts.Scoped
			if !preserve && opts.ComparisonOnly && (entry.Rule == "" || !isComparisonRule(entry.Rule)) {
				preserve = true
			}
			if !preserve && entry.File != "" && opts.Dir != "" && len(report.EvaluatedFiles) > 0 && !report.EvaluatedFiles[entry.File] {
				if _, statErr := os.Lstat(filepath.Join(opts.Dir, filepath.FromSlash(entry.File))); statErr == nil {
					preserve = true
				}
			}
			if preserve {
				byID[prevID] = entry
				preserved++
			}
		}
	}
	for _, finding := range report.Findings {
		if !IsGap(finding.Status) {
			continue
		}
		stableID := findingID(finding, id)
		if strings.TrimSpace(stableID) == "" {
			return WriteBaselineResult{}, fmt.Errorf("baseline %q: gap at %s:%d has no stable ID", path, finding.File, finding.Line)
		}
		if _, exists := byID[stableID]; exists {
			continue
		}
		var reason string
		if prevEntry, ok := prev.entries[stableID]; ok {
			if matched, _ := matchBaselineEntry(prevEntry, finding); matched {
				reason = prevEntry.Reason
			}
		}
		if reason == "" && finding.LegacyID != "" {
			if prevEntry, ok := prev.entries[finding.LegacyID]; ok {
				if matched, _ := matchBaselineEntry(prevEntry, finding); matched {
					reason = prevEntry.Reason
				}
			}
		}
		entryFile := finding.File
		if finding.IdentityFile != "" {
			entryFile = finding.IdentityFile
		}
		byID[stableID] = BaselineEntry{
			ID:         stableID,
			File:       entryFile,
			Line:       finding.Line,
			Rule:       finding.Rule,
			Expression: finding.Expression,
			Mutation:   finding.Mutation,
			Reason:     reason,
		}
	}
	removed := 0
	if hasPrev {
		for prevID := range prev.ids {
			if _, kept := byID[prevID]; !kept {
				removed++
			}
		}
	}
	document := baselineDocument{
		Schema: baselineSchema,
		IDs:    make([]BaselineEntry, 0, len(byID)),
	}
	for _, entry := range byID {
		document.IDs = append(document.IDs, entry)
	}
	slices.SortFunc(document.IDs, func(a, b BaselineEntry) int {
		return strings.Compare(a.ID, b.ID)
	})
	if err := publishBaseline(path, document); err != nil {
		return WriteBaselineResult{}, err
	}
	return WriteBaselineResult{Count: len(document.IDs), Preserved: preserved, Removed: removed}, nil
}

func isComparisonRule(rule string) bool {
	switch rule {
	case "boundary", "negation", "threshold", "margin":
		return true
	}
	return false
}

// publishBaseline atomically replaces path with document. An existing file
// keeps its permission bits; a new file is created with 0644 minus umask.
// A symlink (or other non-regular file) at path is refused rather than
// followed or replaced: following could overwrite an arbitrary file named by a
// link committed to the repository, and replacing would silently detach a
// shared baseline.
func publishBaseline(path string, document baselineDocument) error {
	perm := os.FileMode(0o644)
	preserveMode := false
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to replace symlink %q with a baseline; pass the link's resolved path instead", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("baseline path %q is not a regular file", path)
		}
		perm = info.Mode().Perm()
		preserveMode = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	file, err := createBaselineTemp(filepath.Dir(path), perm)
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(document); err != nil {
		return err
	}
	if preserveMode {
		// OpenFile applies the umask; restore the exact existing bits.
		if err := file.Chmod(perm); err != nil {
			return err
		}
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func createBaselineTemp(dir string, perm os.FileMode) (*os.File, error) {
	var suffix [8]byte
	for attempt := 0; ; attempt++ {
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, err
		}
		name := filepath.Join(dir, ".tmt-baseline-"+hex.EncodeToString(suffix[:]))
		file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, os.ErrExist) || attempt >= 16 {
			return nil, err
		}
	}
}
