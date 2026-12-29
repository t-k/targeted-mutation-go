package campaign

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
)

func auditVerdict(status string) string {
	switch status {
	case "killed", "non-viable":
		return status
	case "input-gap", "assertion-gap", "source-survivor":
		return "survived"
	}
	return ""
}

// auditCandidate is a probe or batch verdict that a source edit can check.
type auditCandidate struct {
	batched bool
	finding Finding
	job     sourceJob
	focus   *focusedRun // what confirmed a timeout, if not the whole package
}

// auditSample picks n candidates in a reproducible order that alternates
// between files and, within a file, between rules, so a small sample does not
// stop in the first file. Ties are broken by a hash of the finding ID, which
// does not favor any position in a file.
func auditSample(candidates []auditCandidate, n int) []auditCandidate {
	if len(candidates) <= n {
		return candidates
	}
	type ranked struct {
		index                int
		fileRound, ruleRound int
		hash                 string
	}
	order := make([]ranked, len(candidates))
	for i, c := range candidates {
		order[i] = ranked{index: i, hash: stableHash(c.finding.ID)}
	}
	byHash := func(a, b ranked) int { return strings.Compare(a.hash, b.hash) }
	slices.SortStableFunc(order, byHash)
	ruleRounds := make(map[[2]string]int)
	for i := range order {
		f := candidates[order[i].index].finding
		key := [2]string{f.File, f.Rule}
		order[i].ruleRound = ruleRounds[key]
		ruleRounds[key]++
	}
	slices.SortStableFunc(order, func(a, b ranked) int { return a.ruleRound - b.ruleRound })
	fileRounds := make(map[string]int)
	for i := range order {
		file := candidates[order[i].index].finding.File
		order[i].fileRound = fileRounds[file]
		fileRounds[file]++
	}
	slices.SortStableFunc(order, func(a, b ranked) int { return cmp.Or(a.fileRound-b.fileRound, byHash(a, b)) })
	order = order[:n]
	slices.SortFunc(order, func(a, b ranked) int { return a.index - b.index })
	sample := make([]auditCandidate, n)
	for i, r := range order {
		sample[i] = candidates[r.index]
	}
	return sample
}

// auditCandidates lists every completed probe or batch verdict that has a source form.
func (s *session) auditCandidates(probes []probeJob, completed []sourceResult, sourceCompleted []sourceResult) []auditCandidate {
	var candidates []auditCandidate
	for i, probe := range probes {
		f := completed[i].finding
		if f.Status == "" && probe.predicted && len(probe.consumers) == 0 {
			f = probe.finding
		}
		if auditVerdict(f.Status) == "" {
			continue
		}
		if job, ok := s.probeSourceJob(probe, f); ok {
			candidates = append(candidates, auditCandidate{finding: f, job: job, focus: completed[i].focus})
		}
	}
	for i, job := range s.sources {
		if job.edit == nil || (!sourceCompleted[i].batched && job.edit.Site == nil) {
			continue
		}
		f := sourceCompleted[i].finding
		if auditVerdict(f.Status) == "" || (!sourceCompleted[i].batched && f.Evidence != "replayed" && f.Evidence != "observed") {
			continue
		}
		candidates = append(candidates, auditCandidate{finding: f, job: job, batched: sourceCompleted[i].batched, focus: sourceCompleted[i].focus})
	}
	return candidates
}

// auditProbes checks the sampled verdicts with real source edits.
func (s *session) auditProbes(ctx context.Context, report *Report, sample []auditCandidate, baseline commandResult) error {
	for _, candidate := range sample {
		if err := ctx.Err(); err != nil {
			return err
		}
		f := candidate.finding
		job := candidate.job
		// Do not carry evidence of the original verdict into the independent run.
		job.finding.Status, job.finding.Evidence, job.finding.Detail = "", "", ""
		job.finding.Tests, job.finding.Witness, job.finding.LikelyEquivalent = nil, nil, nil
		// A binary control cannot establish that the same tests pass under
		// go test with an overlay. Only reuse an exact, validated selection.
		audit := s
		if focus := candidate.focus; focus != nil {
			names := topLevelTests(f.Tests)
			if len(names) > 0 && exactTestsPattern(names) == focus.pattern {
				control := s.serialControl(ctx, baseline.inventory, &job)
				if _, ok := control(focus.pkg, names, focus.limit); ok {
					audit = s.focusedOn(focus)
				}
			}
		}
		result := audit.runIndividualSource(ctx, job, baseline)
		if result.err != nil {
			return result.err
		}
		report.SourceRuns += result.runs
		report.Audited++
		report.AuditedIDs = append(report.AuditedIDs, f.ID)
		result.rejectSignal()
		if sourceTimeoutIsKill(result) && s.cfg.rechecksTimeouts() {
			result.finding.killByTimeout()
		}
		got := result.finding.Status
		if auditVerdict(f.Status) == auditVerdict(got) {
			continue
		}
		f.Rule, f.Evidence = "audit", "source-replay"
		origin := "probe"
		if candidate.batched {
			origin = "batch"
		}
		f.Detail = fmt.Sprintf("%s verdict %s, source verdict %s", origin, f.Status, got)
		f.Tests, f.Witness = result.finding.Tests, nil
		if auditVerdict(got) == "" {
			f.Status = "not-evaluated"
			if result.finding.Detail != "" {
				f.Detail += "\n" + result.finding.Detail
			}
		} else {
			f.Status = "audit-disagreement"
			if s.auditCorrections == nil {
				s.auditCorrections = make(map[string]Finding)
			}
			s.auditCorrections[f.ID] = result.finding
			// Invalidate the candidate before identify assigns the audit finding its own ID.
			if s.journal != nil {
				if err := s.journal.Invalidate(editGroup(f)); err != nil {
					return err
				}
			}
		}
		s.identify(&f)
		report.add(f, s.cfg.KilledFindings)
	}
	s.warnEmptyAudit(report)
	return nil
}

func (s *session) warnEmptyAudit(report *Report) {
	if s.cfg.Audit > 0 && report.Audited == 0 && s.cfg.Warn != nil {
		fmt.Fprintf(s.cfg.Warn, "note: --audit %d matched 0 auditable candidate(s)\n", s.cfg.Audit)
	}
}

// Replace rejected verdicts once, including hidden checkpoint findings.
// Keep the separate audit diagnostic even when the replacement is hidden.
func (s *session) applyAuditCorrections(report *Report, observed []Finding) {
	if len(s.auditCorrections) == 0 {
		return
	}
	rejected := func(f Finding) bool { _, ok := s.auditCorrections[f.ID]; return ok }
	report.Findings = slices.DeleteFunc(report.Findings, rejected)
	s.hiddenFindings = slices.DeleteFunc(s.hiddenFindings, rejected)
	for i, old := range observed {
		f, ok := s.auditCorrections[old.ID]
		if !ok {
			continue
		}
		switch old.Status {
		case "killed":
			report.Killed--
			if isTimeoutKill(old) {
				report.TimedOut--
			}
			if s.isIgnored(old) {
				loc := ignoreLocation{file: old.File, line: old.Line}
				s.killedIgnored[loc]--
				if s.killedIgnored[loc] == 0 {
					delete(s.killedIgnored, loc)
				}
			}
		case "non-viable":
			report.Rejected--
		default:
			if s.isIgnored(old) {
				report.Suppressed--
			}
		}
		delete(report.EvaluatedIDs, old.ID)
		delete(report.EvaluatedIDs, old.LegacyID)
		observed[i] = f
		s.recordFinding(report, f, isTimeoutKill(f))
	}
}
