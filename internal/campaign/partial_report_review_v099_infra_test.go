package campaign

import (
	"path/filepath"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
)

// An interrupted run is never a complete verdict, even when every dispatched job
// finished before the cancel (Campaign.tla InterruptedIsIncomplete).
func TestFinalizePartialReportWithAllJobsFinishedIsStillIncomplete(t *testing.T) {
	s := session{killGraceStats: &killGraceCounter{}}
	var report Report
	s.finalizePartialReport(&report, nil, nil, []sourceResult{
		{jobResult: jobResult{finding: Finding{ID: "a", Status: "killed"}, runs: 1}},
	}, false)
	if !report.Interrupted || report.Unevaluated != 0 || report.Incomplete != 1 || report.Evaluation != "incomplete" {
		t.Fatalf("expected Interrupted, Unevaluated=0, Incomplete=1, Evaluation=incomplete; got %+v", report)
	}
}

// cachedEdit persists only checkpoint verdicts: a cancelled or errored replay must
// be re-run on resume, never restored (Campaign.tla CancelledNotPersisted).
func TestCachedEditPersistsOnlyCheckpointVerdicts(t *testing.T) {
	for _, tc := range []struct {
		status  string
		persist bool
	}{
		{"killed", true},
		{"cancelled", false},
		{"error", false},
		{"timeout", false}, // source.go reports an unresolved replay timeout as "timeout"
		{"timed-out", false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			journal, err := checkpoint.Open[checkpointFinding](filepath.Join(t.TempDir(), "ckpt.jsonl"), "fp")
			if err != nil {
				t.Fatal(err)
			}
			defer journal.Close()
			s := &session{journal: journal}
			f := Finding{ID: "id-" + tc.status, File: "a.go", StartLine: 1}
			result := s.cachedEdit(f, nil, nil, func() sourceResult {
				return sourceResult{jobResult: jobResult{finding: Finding{ID: f.ID, Status: tc.status}}}
			})
			if result.err != nil {
				t.Fatal(result.err)
			}
			_, stored := journal.Get(s.cachedEditKey(f, nil, nil))
			if stored != tc.persist {
				t.Fatalf("status %q: stored in checkpoint = %t, want %t", tc.status, stored, tc.persist)
			}
		})
	}
}
