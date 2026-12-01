package reporting

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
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
	Scoped bool
}

// WriteBaselineResult summarizes the baseline snapshot written to disk.
type WriteBaselineResult struct {
	Count     int
	Preserved int
	Removed   int
}

// Suppresses reports whether a known gap may be hidden without hiding errors.
func (b Baseline) Suppresses(finding campaign.Finding, id func(campaign.Finding) string) bool {
	if !IsGap(finding.Status) {
		return false
	}
	if _, known := b.ids[findingID(finding, id)]; known {
		return true
	}
	if finding.LegacyID != "" {
		if _, known := b.ids[finding.LegacyID]; known {
			return true
		}
	}
	return false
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
	if hasPrev && opts.Scoped {
		for prevID, entry := range prev.entries {
			if !report.EvaluatedIDs[prevID] {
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
		reason := prev.reasons[stableID]
		if reason == "" && finding.LegacyID != "" {
			reason = prev.reasons[finding.LegacyID]
		}
		byID[stableID] = BaselineEntry{
			ID:         stableID,
			File:       finding.File,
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

func publishBaseline(path string, document baselineDocument) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".tmt-baseline-*")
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
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
