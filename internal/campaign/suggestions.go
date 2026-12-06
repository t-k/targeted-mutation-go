package campaign

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func exactTestPattern(name string) string {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	return strings.Join(parts, "/")
}

func witnessCall(site *target.Site, input string) string {
	if site.Callable == "" {
		return ""
	}
	args := slices.Clone(site.Arguments)
	args[site.InputArgument] = input
	return site.Callable + "(" + strings.Join(args, ", ") + ")"
}

func (s *session) suggestAssertions(ctx context.Context, report *Report, jobs []probeJob) {
	probes := make(map[string]probeJob, len(jobs))
	for _, job := range jobs {
		probes[job.finding.ID] = job
	}
	for i := range report.Findings {
		f := &report.Findings[i]
		job, ok := probes[f.ID]
		if !ok || f.Status != "assertion-gap" || ctx.Err() != nil {
			continue
		}
		// Each run is already bounded by cfg.Timeout; this is the separate
		// total budget for all runs spent on one gap.
		bounded, cancel := context.WithTimeout(ctx, suggestionBudget(s.cfg.Timeout))
		trials, reason := s.suggestProbeAssertion(bounded, f, job)
		if reason == "" && bounded.Err() != nil {
			reason = "time budget exhausted"
		}
		cancel()
		if reason != "" && ctx.Err() == nil {
			appendFindingDetail(f, fmt.Sprintf("assertion suggestions incomplete: %s after %d trials; remaining tests were not examined", reason, trials))
		}
	}
}

const (
	maxSuggestionTrials     = 32
	suggestionBudgetRuns    = 16
	maxSuggestionBudgetSpan = 10 * time.Minute
)

// suggestionBudget is the total time one assertion gap may spend on
// suggestion runs: several per-run timeouts, capped so a large timeout does
// not stall the report.
func suggestionBudget(perRun time.Duration) time.Duration {
	return max(min(perRun*suggestionBudgetRuns, maxSuggestionBudgetSpan), perRun+perRun/2)
}

// suggestProbeAssertion returns the number of trials used and, when it
// stopped before examining every candidate test, why.
func (s *session) suggestProbeAssertion(ctx context.Context, f *Finding, job probeJob) (trials int, reason string) {
	const maxTrials = maxSuggestionTrials
	stop := func() (int, string) {
		if ctx.Err() != nil {
			return trials, "time budget exhausted"
		}
		return trials, fmt.Sprintf("trial limit %d reached", maxTrials)
	}
	for _, bin := range job.consumers {
		// TestMain or initialization can touch a site without any selected test.
		base, outside, ok := s.observeTest(ctx, bin, job.site.ID, "^$", "")
		if !ok || base.kind != "passed" || outside.Flags != 0 || len(base.tests) != 0 {
			continue
		}
		// parentStatus: 0 = unchecked, 1 = clean, 2 = setup infected or unconfirmed
		parentStatus := make(map[string]uint8)
		for _, name := range leafTests(bin.tests) {
			if trials == maxTrials || ctx.Err() != nil {
				return stop()
			}
			skipLeaf := false
			for idx := strings.IndexByte(name, '/'); idx >= 0; {
				ancestor := name[:idx]
				state := parentStatus[ancestor]
				if state == 0 {
					trials++
					parentSetupPattern := exactTestPattern(ancestor) + "/^$"
					parentBase, parentSeen, parentOK := s.observeTest(ctx, bin, job.site.ID, parentSetupPattern, "")
					if !parentOK || parentBase.kind != "passed" {
						state = 2
					} else if job.candidate.Infects(job.site.Op, parentSeen) {
						state = 2
						if trials == maxTrials || ctx.Err() != nil {
							return stop()
						}
						trials++
						s.recordSuggestedAssertion(ctx, f, bin, job, ancestor)
					} else {
						state = 1
					}
					parentStatus[ancestor] = state
				}
				if state == 2 {
					skipLeaf = true
					break
				}
				if trials == maxTrials || ctx.Err() != nil {
					return stop()
				}
				next := strings.IndexByte(name[idx+1:], '/')
				if next < 0 {
					break
				}
				idx += 1 + next
			}
			if skipLeaf || trials == maxTrials || ctx.Err() != nil {
				if trials == maxTrials || ctx.Err() != nil {
					return stop()
				}
				continue
			}
			trials++
			s.recordSuggestedAssertion(ctx, f, bin, job, name)
		}
	}
	return trials, ""
}

func (s *session) recordSuggestedAssertion(ctx context.Context, f *Finding, bin *consumer, job probeJob, name string) {
	pattern := exactTestPattern(name)
	original, seen, ok := s.observeTest(ctx, bin, job.site.ID, pattern, "")
	if !ok || original.kind != "passed" || !slices.Contains(original.events, "pass:"+name) ||
		!job.candidate.Infects(job.site.Op, seen) {
		return
	}
	mutated, activated, ok := s.observeTest(ctx, bin, job.site.ID, pattern, selector(job.site, job.candidate))
	if !ok || mutated.kind != "passed" || activated.Flags&24 != 24 || !sameInventory(original.events, mutated.events) {
		return
	}
	if !slices.Contains(f.Tests, name) {
		f.Tests = append(f.Tests, name)
	}
	if f.Witness == nil && job.site.Domain != nil {
		f.Witness = observedWitness(job, seen)
	}
	if (f.Witness == nil || f.Witness.Call == "") && f.Detail == "" {
		var lines []string
		if job.site.Domain == nil {
			if cond := observedConditionDetail(job, seen); cond != "" {
				lines = append(lines, cond)
			}
		}
		if job.site.Callable == "" {
			if job.site.Domain == nil {
				lines = append(lines, fmt.Sprintf("assertion code not synthesized: comparison between non-constant operands cannot synthesize a single-argument call; check the call in %s", name))
			} else {
				lines = append(lines, fmt.Sprintf("assertion code not synthesized: expression is not a direct top-level function return; check the call in %s", name))
			}
		}
		if len(lines) > 0 {
			f.Detail = strings.Join(lines, "\n")
		}
	}
}

func observedConditionDetail(job probeJob, seen analysis.Summary) string {
	site, candidate := job.site, job.candidate
	origMask := site.Op.Mask()
	mutMask := candidate.Op.Mask()
	if site.Float {
		origMask = site.Op.FloatMask()
		mutMask = candidate.Op.FloatMask()
	}
	for _, rel := range []struct {
		flag uint64
		sym  string
	}{
		{analysis.Equal, "=="},
		{analysis.Less, "<"},
		{analysis.Greater, ">"},
	} {
		if seen.Flags&rel.flag == 0 {
			continue
		}
		orig := origMask&rel.flag != 0
		mut := mutMask&rel.flag != 0
		if orig != mut {
			return fmt.Sprintf("distinguishing condition: %s %s %s (original: %t, mutant: %t)", site.Left, rel.sym, site.Right, orig, mut)
		}
	}
	return ""
}

func leafTests(events []string) []string {
	var names []string
	for _, event := range events {
		if name, ok := strings.CutPrefix(event, "pass:"); ok && strings.HasPrefix(name, "Test") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		index, _ := slices.BinarySearch(names, name+"/")
		return index < len(names) && strings.HasPrefix(names[index], name+"/")
	})
}

func (s *session) observeTest(ctx context.Context, bin *consumer, site int, pattern, mutation string) (commandResult, analysis.Summary, bool) {
	trace, err := newTrace(s.scratch, len(s.sites))
	if err != nil {
		return commandResult{}, analysis.Summary{}, false
	}
	defer os.Remove(trace)
	run := s.runBinaryPattern(ctx, bin, trace, mutation, pattern)
	data, err := readTrace(trace, len(s.sites))
	if err != nil {
		return run, analysis.Summary{}, false
	}
	return run, summary(data, site), true
}

func observedWitness(job probeJob, seen analysis.Summary) *Witness {
	site, candidate := job.site, job.candidate
	for _, point := range []struct{ flag, value uint64 }{{analysis.Equal, site.Domain.Pivot}, {analysis.Less, seen.Below}, {analysis.Greater, seen.Above}} {
		if seen.Flags&point.flag == 0 {
			continue
		}
		original := analysis.Evaluate(site.Op, point.value, site.Domain.Pivot)
		mutant := analysis.Evaluate(candidate.Op, point.value, candidate.Pivot)
		if original != mutant && site.Domain.Possible(point.value) {
			rawInput := rankString(*site.Domain, point.value)
			return &Witness{Input: rawInput, DisplayInput: durationRankString(site, point.value), Operand: site.Left, Original: original, Mutant: mutant, Call: witnessCall(site, rawInput)}
		}
	}
	return nil
}
