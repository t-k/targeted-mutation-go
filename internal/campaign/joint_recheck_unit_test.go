package campaign

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestUndisturbedToleratesOnlyTheAllowedSlowdown(t *testing.T) {
	for _, tc := range []struct {
		alone, run time.Duration
		want       bool
	}{
		{time.Second, 900 * time.Millisecond, true},
		{time.Second, 1300 * time.Millisecond, true},
		{time.Second, 1301 * time.Millisecond, false},
		{minControl, 300 * time.Millisecond, true},
		{minControl, 301 * time.Millisecond, false},
		{100 * time.Millisecond, time.Second, false},
	} {
		if got := undisturbed(tc.alone, tc.run); got != tc.want {
			t.Errorf("undisturbed(%s, %s) = %t, want %t", tc.alone, tc.run, got, tc.want)
		}
	}
	// Whatever a control tolerates, the longer limit makes up for.
	for alone := minControl; alone < time.Minute; alone += 37 * time.Millisecond {
		if slow := jointLimit(alone) + time.Millisecond; undisturbed(alone, slow) {
			t.Fatalf("a control of %s may take %s, beyond the longer limit", alone, slow)
		}
	}
}

// A joint run counts only if every control run passed, ran the tests of the baseline
// and kept its speed, and if the control ran until the end. The clock is virtual, so
// the load of the machine does not move the boundaries.
func TestRunWithControl(t *testing.T) {
	good := commandResult{kind: "passed", events: []string{"run:TestA", "pass:TestA"}, elapsed: 300 * time.Millisecond}
	slow, failed, fewer := good, good, good
	slow.elapsed = 3 * time.Second
	failed.kind = "failed"
	fewer.events = []string{"run:TestA", "skip:TestA"}
	lasting := func(d time.Duration) commandResult {
		r := good
		r.elapsed = d
		return r
	}
	// The second control run starts after 400ms: a run of 300ms and the pause.
	const second = 300*time.Millisecond + controlPause
	for name, tc := range map[string]struct {
		runs  []commandResult // the last one repeats
		block bool            // the first control run lasts as long as the work
		lasts time.Duration   // the work, unless a bad control ends it before
		want  bool
	}{
		"undisturbed": {runs: []commandResult{good}, want: true},
		// The last control run has to start in the second half.
		"control starts halfway":      {runs: []commandResult{good, lasting(second)}, lasts: second + time.Millisecond, want: true},
		"control starts before":       {runs: []commandResult{good, lasting(second + time.Millisecond)}, lasts: second + time.Millisecond},
		"work ends during the pause":  {runs: []commandResult{good}, lasts: second - time.Millisecond},
		"work ends during the second": {runs: []commandResult{good}, lasts: second + time.Millisecond, want: true},
		"always slow":                 {runs: []commandResult{slow}},
		// The mean of many fast runs would hide the slow one.
		"slow once":                    {runs: []commandResult{good, good, slow, good}},
		"a hanging mutant holds locks": {runs: []commandResult{good, failed}},
		"other tests":                  {runs: []commandResult{good, fewer}},
		"no control near the end":      {runs: []commandResult{good}, block: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, stopped := 0, false
				workDone := make(chan struct{})
				j := &jointRun{inventory: good.events, control: func(context.Context) commandResult {
					calls++
					run := tc.runs[min(calls, len(tc.runs))-1]
					time.Sleep(run.elapsed)
					if tc.block {
						<-workDone
					}
					return run
				}}
				lasts := tc.lasts
				if lasts == 0 {
					lasts = 20*time.Second + time.Millisecond // not when a control run starts or ends
				}
				got := j.runWithControl(t.Context(), good.elapsed, func(ctx context.Context) {
					defer close(workDone)
					select {
					case <-ctx.Done():
						stopped = true
					case <-time.After(lasts):
					}
				})
				if got != tc.want {
					t.Errorf("runWithControl = %t after %d control runs, want %t", got, calls, tc.want)
				}
				if early := !tc.want && !tc.block && tc.lasts == 0; stopped != early {
					t.Errorf("work stopped early: %t, want %t", stopped, early)
				}
			})
		})
	}
}

func TestJointWorkers(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(*Config)
		procs, want int
	}{
		"a job for the control": {func(*Config) {}, 16, 3},
		"half the processors":   {func(cfg *Config) { cfg.Jobs = 1000 }, 16, 8},
		"three jobs":            {func(cfg *Config) { cfg.Jobs = 3 }, 4, 2},
		"two jobs":              {func(cfg *Config) { cfg.Jobs = 2 }, 16, 0},
		"two processors":        {func(*Config) {}, 2, 0},
		"default mode":          {func(cfg *Config) { cfg.TimeoutRecheck = TimeoutRecheckSerial }, 16, 0},
		"mode not set":          {func(cfg *Config) { cfg.TimeoutRecheck = "" }, 16, 0},
		"no recheck":            {func(cfg *Config) { cfg.TimeoutRecheck = TimeoutRecheckNone }, 16, 0},
		"cleanup hook":          {func(cfg *Config) { cfg.AfterAbnormalExit = "true" }, 16, 0},
	} {
		s := &session{cfg: Config{Jobs: 4, TimeoutRecheck: TimeoutRecheckJoint}}
		tc.change(&s.cfg)
		if got := s.jointWorkers(tc.procs); got != tc.want {
			t.Errorf("%s: %d mutants at once, want %d", name, got, tc.want)
		}
	}
}

// Only a rerun that exceeds the longer limit in the same package next to a steady
// control settles a timeout. All reruns are counted, also those that settle nothing.
// The control and the reruns are fakes on a virtual clock, so neither the load nor the
// number of processors decides.
func TestJointRecheckPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "joint-recheck.tsv", "Control", "Rerun", "Timeouts", "Campaign") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testJointRecheck(t, row) })
		})
	}
}

// testJointRecheck checks one row of joint-recheck.tsv in a synctest bubble.
func testJointRecheck(t *testing.T, row []string) {
	const pkg = "example.org/joint"
	good := commandResult{kind: "passed", events: []string{"run:TestA", "pass:TestA"}, elapsed: 300 * time.Millisecond}
	bad := map[string]commandResult{}
	for name, change := range map[string]func(*commandResult){
		"slow-once":   func(r *commandResult) { r.elapsed = 3 * time.Second },
		"failed":      func(r *commandResult) { r.kind = "failed" },
		"other-tests": func(r *commandResult) { r.events = []string{"run:TestA", "skip:TestA"} },
		"skips-alone": func(r *commandResult) { r.events = []string{"run:TestA", "skip:TestA"} },
		"short":       func(r *commandResult) { r.elapsed = 20 * time.Millisecond },
		"fails-alone": func(r *commandResult) { r.kind = "failed" },
	} {
		r := good
		change(&r)
		bad[name] = r
	}
	hangs := jobResult{finding: Finding{Status: "timeout"}, deadlineExceeded: true, timedOutPkg: pkg, runs: 1}
	elsewhere, early, failure := hangs, hangs, hangs
	elsewhere.timedOutPkg = "example.org/other"
	early.deadlineExceeded = false
	failure.err = errors.New("no trace")
	reruns := map[string]jobResult{"hangs": hangs, "ends": {finding: Finding{Status: "assertion-gap"}, runs: 1},
		"other-package": elsewhere, "too-early": early, "error": failure}

	external := hangs
	external.signalKilled = true
	reruns["signal"] = external
	external.finding.Status = "killed"
	reruns["promoted-signal"] = external

	const workers = 2
	control, rerun, stops := row[0], row[1], row[3] == "stops-at-error"
	timeouts, err := strconv.Atoi(row[2])
	if err != nil {
		t.Fatal(err)
	}
	s := &session{cfg: Config{Jobs: 3, TimeoutRecheck: TimeoutRecheckJoint, Timeout: 4 * time.Second}}
	var results []sourceResult
	for range timeouts {
		results = append(results, sourceResult{jobResult: hangs, replays: 1, skipped: 5})
	}
	if stops {
		results = append(results, sourceResult{jobResult: jobResult{err: errors.New("stop")}})
	}
	badAlone := control == "skips-alone" || control == "short" || control == "fails-alone"
	var started atomic.Int32
	calls := 0
	j := jointRun{session: s, pkg: pkg, inventory: good.events, isKill: sourceTimeoutIsKill, control: func(context.Context) commandResult {
		calls++
		run := good
		if badAlone || control != "steady" && started.Load() == workers {
			run = bad[control]
		}
		time.Sleep(run.elapsed)
		return run
	}}
	confirmed := 0
	pkgs, candidates := jointCandidates(results)
	for _, pkg := range pkgs {
		confirmed += j.confirm(t.Context(), workers, candidates[pkg], results, func(int) recheckJob {
			return recheckJob{jointly: func(ctx context.Context, extended *session) sourceResult {
				started.Add(1)
				if extended.cfg.Timeout != 6*time.Second || extended.cfg.Jobs != 1 {
					t.Errorf("joint limit %s with %d jobs", extended.cfg.Timeout, extended.cfg.Jobs)
				}
				// Long enough for many control runs, and no multiple of their period.
				select {
				case <-time.After(extended.cfg.Timeout + 50*time.Millisecond):
					if control != "steady" {
						t.Error("a bad control did not end the joint run")
					}
				case <-ctx.Done(): // given up because of the control
					if control == "steady" {
						t.Error("a steady control ended the joint run")
					}
				}
				return sourceResult{jobResult: reruns[rerun], timedOutKilled: rerun == "promoted-signal", replays: 2}
			}}
		})
	}
	ran := 0
	if timeouts >= 2 && !stops && !badAlone {
		ran = workers // a third one is left for the serial recheck
	}
	want := 0
	if control == "steady" && rerun == "hangs" {
		want = ran
	}
	if confirmed != want || int(started.Load()) != ran {
		t.Errorf("%d kills in %d joint runs, want %d in %d", confirmed, started.Load(), want, ran)
	}
	if stops && calls != 0 {
		t.Errorf("%d control runs in a campaign that stops", calls)
	}
	kills := 0
	for i, r := range results[:timeouts] {
		switch {
		case r.serial || r.skipped != 5:
			t.Errorf("result %d: %+v", i, r)
		case r.finding.Status == "killed" && r.finding.Detail == timeoutKillDetail && r.timedOutKilled:
			kills++
		case r.finding.Status != "timeout":
			t.Errorf("an unproven timeout became %q", r.finding.Status)
		}
		wantRuns, wantReplays := 1, 1
		if i < ran {
			wantRuns, wantReplays = 2, 3
		}
		if r.runs != wantRuns || r.replays != wantReplays {
			t.Errorf("result %d counts %d runs and %d replays, want %d and %d", i, r.runs, r.replays, wantRuns, wantReplays)
		}
	}
	if kills != want {
		t.Errorf("%d kills in the results, want %d", kills, want)
	}
}
