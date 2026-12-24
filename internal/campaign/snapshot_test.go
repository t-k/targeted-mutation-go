package campaign

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func TestCheckpointSnapshotPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "snapshot.tsv", "Path", "Ignored", "Current", "Show") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/demo\n\ngo 1.26.0\n")
			if row[2] != "missing" {
				line := "var value = 1"
				if row[2] == "ignore" {
					line += " // tmt:ignore"
				}
				fixture(t, dir, "a.go", "package demo\n"+line+"\n")
			}
			path := filepath.Join(t.TempDir(), "journal")
			j, err := checkpoint.Open[checkpointFinding](path, "snapshot")
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			s := session{journal: j, cfg: Config{Dir: dir}}
			if row[0] == "final" {
				s.cfg.Since = "HEAD"
			}
			ignored := row[1] == "yes"
			if ignored {
				s.ignored = map[string]map[int]target.IgnoreDirective{"a.go": {2: {All: true}}}
			}
			var r Report
			if row[0] == "final" {
				s.recordFinding(&r, Finding{ID: "outside", Status: "killed"}, false)
				s.resetReportToScope(&r, s.productionScope, nil, nil)
			}
			for _, f := range []Finding{{ID: "gap", LegacyID: "legacy", File: "a.go", Line: 2, Status: "input-gap"}, {ID: "kill", File: "a.go", Line: 3, Status: "killed"}} {
				s.recordFinding(&r, f, false)
				switch row[0] {
				case "observed":
					err = s.storeCachedFinding(f, nil, nil, f, nil)
				case "replay":
					err = s.cachedEdit(f, nil, nil, func() sourceResult { return sourceResult{jobResult: jobResult{finding: f}} }).err
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if err = s.finish(&r, finishOptions{}); err != nil {
				t.Fatal(err)
			}
			if err = j.Close(); err != nil {
				t.Fatal(err)
			}
			show := row[3] == "yes"
			got, err := Run(context.Background(), Config{Dir: dir, Checkpoint: path, ReportOnly: true, KilledFindings: show})
			if err != nil {
				t.Fatal(err)
			}
			if got.Killed != 1 || got.MutantsRun != 2 || got.Survived != 1 || got.Suppressed != r.Suppressed {
				t.Errorf("killed=%d run=%d survived=%d suppressed=%d, want 1/2/1/%d", got.Killed, got.MutantsRun, got.Survived, got.Suppressed, r.Suppressed)
			}
			var gap, kill bool
			for _, f := range got.Findings {
				if f.ID == "gap" {
					gap = true
					if f.LegacyID != "legacy" {
						t.Errorf("legacy ID = %q", f.LegacyID)
					}
				}
				if f.ID == "kill" {
					kill = true
				}
			}
			if gap == ignored || kill != show {
				t.Errorf("gap=%v kill=%v", gap, kill)
			}
		})
	}
}

func TestCheckpointSnapshotLegacy(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/demo\n\ngo 1.26.0\n")
	fixture(t, dir, "a.go", "package demo\nvar value = 1 // tmt:ignore\n")
	path := filepath.Join(t.TempDir(), "journal")
	writeReportOnlyJournal(t, path, []checkpointFinding{{Finding: Finding{ID: "old", File: "a.go", Line: 2, Status: "input-gap"}}}, "committed", map[string]string{"complete": "true"})
	got, err := Run(context.Background(), Config{Dir: dir, Checkpoint: path, ReportOnly: true})
	if err != nil || got.Suppressed != 1 || len(got.Findings) != 0 {
		t.Fatalf("legacy record: suppressed=%d findings=%v err=%v", got.Suppressed, got.Findings, err)
	}
}

// With a journal, every verdict the live report hides is kept for the final
// generation, with or without --since. Retaining visible results would
// duplicate records in the journal.
func TestCheckpointSnapshotRetention(t *testing.T) {
	for _, row := range loadPICTTable(t, "snapshot.tsv", "Path", "Ignored", "Current", "Show") {
		for _, withJournal := range []bool{true, false} {
			s := session{}
			if withJournal {
				s.journal = &checkpoint.Journal[checkpointFinding]{}
			}
			s.cfg.KilledFindings = row[3] == "yes"
			s.cfg.ShowUnreached = row[3] == "yes"
			ignored := row[1] == "yes"
			var report Report
			for _, status := range []string{"input-gap", "killed", "non-viable", "unreached", "source-survivor", "weakened-test"} {
				f := Finding{Status: status, ID: status}
				s.recordVerdict(&report, f, false, ignored)
			}
			var want []string
			if withJournal {
				if ignored {
					want = append(want, "input-gap")
				}
				if row[3] == "no" {
					want = append(want, "killed")
				}
				if row[3] == "no" && !ignored {
					want = append(want, "unreached")
				}
				if ignored {
					want = append(want, "source-survivor", "weakened-test")
				}
			}
			var got []string
			for _, f := range s.hiddenFindings {
				got = append(got, f.ID)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%v journal=%t: retained %v, want %v", row, withJournal, got, want)
			}
		}
	}
}
