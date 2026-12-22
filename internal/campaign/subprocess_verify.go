package campaign

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

const subprocessSurvivorNote = "tests in this package spawn subprocesses; probe observations do not cover separately built child binaries"

// siteSubprocessTested reports whether the package containing site has tests
// that spawn subprocesses (os.Args[0] re-exec, or package main + os/exec).
func (s *session) siteSubprocessTested(site *target.Site) bool {
	if site == nil || len(s.subprocessTestedPkgs) == 0 {
		return false
	}
	return s.subprocessTestedPkgs[s.sitePkgs[site.ID]]
}

// confirmSubprocessSurvivor re-checks a probe survivor in a subprocess-tested
// package with a real source edit. The probe mutation lives only in the
// instrumented test binary, so a child built with go build (or any process
// that is not the test binary) never sees it, and the probe would report a gap
// that the real mutation does not have. Margin candidates have no single-edit
// source form, and when the overlay cannot be exported to child builds the
// source run would not be meaningful either; both keep the probe verdict with
// an explanatory note.
func (s *session) confirmSubprocessSurvivor(ctx context.Context, job probeJob, res sourceResult, baseline commandResult) sourceResult {
	if res.err != nil || !s.siteSubprocessTested(job.site) {
		return res
	}
	switch res.finding.Status {
	case "input-gap", "assertion-gap":
	default:
		return res
	}
	srcJob, ok := s.probeSourceJob(job, res.finding)
	if !ok {
		res.finding.Detail = appendDetail(res.finding.Detail, subprocessSurvivorNote+" (not source-verified)")
		return res
	}
	if _, ok := overlayGoFlags(s.env.GOFLAGS, filepath.Join(s.scratch, "source-0", "overlay.json")); !ok {
		res.finding.Detail = appendDetail(res.finding.Detail, subprocessSurvivorNote+" (not source-verified: GOFLAGS cannot carry the overlay path)")
		return res
	}
	checked := s.runSource(ctx, srcJob, baseline)
	res.runs += checked.runs
	if checked.err != nil {
		res.err = checked.err
		return res
	}
	switch checked.finding.Status {
	case "killed":
		res.finding.Status, res.finding.Evidence = "killed", "source-replay"
		res.finding.Tests = checked.finding.Tests
		res.finding.Witness = nil
		res.finding.Detail = appendDetail(checked.finding.Detail, "killed by source edit; "+subprocessSurvivorNote)
		res.signalKilled = checked.signalKilled
		res.failedPkg = checked.failedPkg
	case "source-survivor", "assertion-gap":
		note := subprocessSurvivorNote + "; confirmed by source edit"
		if res.finding.Status == "input-gap" {
			// The source run proves survival, not its cause: a child binary
			// may have supplied the distinguishing input and ignored the
			// result. Without child observations, do not claim the input is
			// missing.
			res.finding.Status, res.finding.Evidence = "source-survivor", "source-replay"
			res.finding.Witness = nil
			note += "; child processes may already supply the distinguishing input"
		}
		res.finding.Detail = appendDetail(res.finding.Detail, note)
	default:
		// The source run could not confirm the probe verdict (timeout,
		// build error, unstable, error, non-viable). Adopt its verdict so an
		// unresolved run stays incomplete and is not cached as a gap.
		res.finding.Status, res.finding.Evidence = checked.finding.Status, "source-replay"
		res.finding.Detail = appendDetail(checked.finding.Detail, subprocessSurvivorNote+"; source verification did not confirm the probe verdict")
		res.finding.Witness, res.finding.Tests = nil, checked.finding.Tests
		res.failedPkg = checked.failedPkg
		res.deadlineExceeded = checked.deadlineExceeded
		res.signalKilled = checked.signalKilled
		// The timeout now comes from a binary whose only difference from
		// the passing baseline is the compiled-in edit, so the source rule
		// applies: exceeding the deadline is attributable to the mutant.
		res.activatedChanged = checked.finding.Status == "timeout" && checked.deadlineExceeded
	}
	return res
}

// confirmsWithSource reports whether a survivor of job is checked with a source
// run, which the time estimate has to include.
func (s *session) confirmsWithSource(job probeJob) bool {
	return job.candidate.Kind != "margin" && s.siteSubprocessTested(job.site)
}

// probeSourceJob returns the source edit equivalent to a comparison probe.
// Margins have no single-edit form.
func (s *session) probeSourceJob(job probeJob, f Finding) (sourceJob, bool) {
	site := job.site
	data, ok := s.siteSources[site.File]
	if job.candidate.Kind == "margin" || !ok {
		return sourceJob{}, false
	}
	edit := target.Edit{File: site.File, Start: site.Start, End: site.End, Before: site.Expression, After: "(" + f.Mutation + ")"}
	return sourceJob{source: data, edit: &edit, finding: f, pkgPath: s.sitePkgs[site.ID]}, true
}

func appendDetail(detail, note string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return note
	}
	return detail + "; " + note
}

// overlayGoFlags returns GOFLAGS extended with -overlay=path, preserving the
// flags already configured (go env GOFLAGS). GOFLAGS entries are split with
// cmd/go's quoting rules (single or double quotes, no escapes), so a path with
// spaces is quoted; a path containing both quote kinds, control characters, or
// an existing -overlay setting is refused rather than guessed.
func overlayGoFlags(existing, overlay string) (string, bool) {
	if overlay == "" || strings.ContainsAny(overlay, "\n\r\x00") {
		return "", false
	}
	for _, field := range strings.Fields(existing) {
		name, _, _ := strings.Cut(strings.TrimLeft(field, "-'\""), "=")
		if name == "overlay" {
			return "", false
		}
	}
	flag := "-overlay=" + overlay
	if strings.ContainsAny(flag, " \t'\"") {
		switch {
		case !strings.Contains(flag, "'"):
			flag = "'" + flag + "'"
		case !strings.Contains(flag, `"`):
			flag = `"` + flag + `"`
		default:
			return "", false
		}
	}
	return strings.TrimSpace(existing + " " + flag), true
}
