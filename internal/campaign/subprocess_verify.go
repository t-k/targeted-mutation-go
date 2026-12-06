package campaign

import (
	"context"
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
// source form; they keep the probe verdict with an explanatory note.
func (s *session) confirmSubprocessSurvivor(ctx context.Context, job probeJob, res sourceResult, baseline commandResult) sourceResult {
	if res.err != nil || !s.siteSubprocessTested(job.site) {
		return res
	}
	switch res.finding.Status {
	case "input-gap", "assertion-gap":
	default:
		return res
	}
	data, ok := s.siteSources[job.site.File]
	if job.candidate.Kind == "margin" || !ok {
		res.finding.Detail = appendDetail(res.finding.Detail, subprocessSurvivorNote+" (not source-verified)")
		return res
	}
	site := job.site
	edit := target.Edit{File: site.File, Start: site.Start, End: site.End, Before: site.Expression, After: "(" + res.finding.Mutation + ")"}
	checked := s.runSource(ctx, sourceJob{source: data, edit: &edit, finding: res.finding, pkgPath: s.sitePkgs[site.ID]}, baseline)
	res.replays += checked.runs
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
	case "source-survivor", "assertion-gap":
		res.finding.Detail = appendDetail(res.finding.Detail, subprocessSurvivorNote+"; confirmed by source edit")
	default:
		// Source verification could not decide (build error, timeout,
		// error): keep the probe verdict but say it is unconfirmed.
		res.finding.Detail = appendDetail(res.finding.Detail, subprocessSurvivorNote+"; source verification: "+checked.finding.Status)
	}
	return res
}

func appendDetail(detail, note string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return note
	}
	return detail + "; " + note
}

// overlayGoFlags returns GOFLAGS extended with -overlay=path, preserving the
// flags already configured (go env GOFLAGS). It refuses paths GOFLAGS cannot
// carry unquoted, and an existing -overlay, rather than guessing.
func overlayGoFlags(existing, overlay string) (string, bool) {
	if overlay == "" || strings.ContainsAny(overlay, " \t\n\r'\"\\") {
		return "", false
	}
	for _, field := range strings.Fields(existing) {
		name, _, _ := strings.Cut(strings.TrimLeft(field, "-"), "=")
		if name == "overlay" {
			return "", false
		}
	}
	return strings.TrimSpace(existing + " -overlay=" + overlay), true
}
