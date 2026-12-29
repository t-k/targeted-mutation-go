package campaign

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

// Test processes of parallel workers share ports, files and every other host
// resource. A test that relies on a fixed one can fail because of another
// worker instead of the mutant, which turns a survivor into a false kill or an
// unstable verdict. recheckParallelResults settles such verdicts without other
// workers running.

// minConfirmBudget and confirmBudgetShare bound the time one phase spends on
// confirming kills when no collision has been seen: a tenth of the phase, but
// at least one second.
const (
	minConfirmBudget   = time.Second
	confirmBudgetShare = 10
)

// minRerunBudget keeps short phases from leaving explained kills unconfirmed.
const minRerunBudget = 2 * time.Minute

// rerunLimitDetail explains the unstable verdict of a kill beyond rerunBudget.
const rerunLimitDetail = "killed only by tests that collide with other workers, and not confirmed serially within the limit for reruns; pass --jobs 1 to evaluate it without other workers"

// rerunBudget bounds the time one phase spends on evaluating kills again that a
// known collision explains: the phase times the number of workers. This is only
// an estimate of --jobs 1, because colliding tests end a parallel run early and
// resumed kills take no time. Without a rerun such a kill may be false, so the
// kills beyond the limit are reported as unstable.
func (s *session) rerunBudget(phase time.Duration) time.Duration {
	if s.cfg.RerunLimit != 0 {
		return s.cfg.RerunLimit
	}
	return max(minRerunBudget, phase*time.Duration(s.cfg.Jobs))
}

// recheckJob describes how to evaluate one candidate again. confirm gets a
// session whose test selection is narrowed to the tests that failed.
type recheckJob struct {
	finding Finding
	site    *target.Site
	reached []*consumer
	rerun   func(*session) sourceResult
	control focusControl
	confirm func(*session) sourceResult
	// jointly is rerun with a context of its own, for a run that may be given up.
	jointly func(context.Context, *session) sourceResult
}

// collisionLog collects the tests that failed only while other workers ran.
type collisionLog struct {
	isolatedPkgs map[string]bool
	mu           sync.Mutex
	changed      int
	// crashed counts changed verdicts from crashes that no test can be blamed for.
	crashed int
	tests   map[string]bool
}

func (c *collisionLog) add(tests []string, unattributed bool) {
	c.suspect(tests)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changed++
	if unattributed {
		c.crashed++
	}
}

// suspect records colliding tests before any verdict is known to have changed.
func (c *collisionLog) suspect(tests []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tests == nil {
		c.tests = make(map[string]bool)
	}
	for _, name := range topLevelTests(tests) {
		c.tests[name] = true
	}
}

// explains reports whether every failing test is known to collide, so the
// failures are no evidence against the mutant.
func (c *collisionLog) explains(tests []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := topLevelTests(tests)
	return len(names) != 0 && !slices.ContainsFunc(names, func(name string) bool { return !c.tests[name] })
}

// without returns the tests that are not known to collide.
func (c *collisionLog) without(tests []string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(tests), func(test string) bool {
		name, _, _ := strings.Cut(test, "/")
		return c.tests[name]
	})
}

// warn prints at most one line per campaign.
func (c *collisionLog) warn(out io.Writer, jobs int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.changed == 0 || out == nil {
		return
	}
	names := "no failing test was recorded"
	if c.crashed != 0 {
		names = "a test process crashed and did not tell which test caused it"
	}
	if len(c.tests) != 0 {
		names = "failed only in parallel: " + summarizeList(slices.Sorted(maps.Keys(c.tests)), 5)
	}
	fmt.Fprintf(out, "warning: %d verdict(s) from --jobs %d changed when rerun serially (%s); these tests probably share a fixed port, file, or directory with other workers, or are flaky. The serial verdicts are reported; pass --jobs 1 to avoid the collisions\n",
		c.changed, jobs, names)
}

func topLevelTests(tests []string) []string {
	var names []string
	for _, test := range tests {
		name, _, _ := strings.Cut(test, "/")
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func inconclusiveInParallel(status string) bool {
	return status == "unstable" || status == "build-error"
}

// recheckParallelResults reruns, one at a time, the verdicts of a parallel
// phase that a collision between workers can explain: every unstable or
// build-error verdict, every signal-killed error, every kill made only by tests known to collide, and,
// within count and time limits, the failing tests of the other kills. Kills are sampled
// so that each failing test is confirmed once before any of them is confirmed
// again; the tests of kills the budget does not reach are checked together by
// findCollidingTests. The kills of colliding tests have a larger budget of their
// own; those beyond it become unstable, because nothing supports them. A kill that
// neither a rerun nor the check can vouch for stays provisional in the checkpoint,
// so a later run evaluates or confirms it again. It stops silently when ctx is
// done; the caller reports the partial campaign.
func (s *session) recheckParallelResults(ctx context.Context, phase time.Duration, results []sourceResult, job func(int) recheckJob) error {
	inconclusive, kills, ok := s.selectRechecks(results)
	if !ok {
		return nil
	}
	progress := startProgress(s.cfg.Warn, "serial rechecks of parallel verdicts", len(inconclusive)+len(kills))
	defer progress.stop()
	for _, i := range inconclusive {
		if err := s.rerunSerially(ctx, &results[i], job(i)); err != nil || ctx.Err() != nil {
			return err
		}
		progress.record(results[i].finding.Status)
	}
	if len(kills) > 0 {
		s.prepareIsolation()
	}
	budget := max(minConfirmBudget, phase/confirmBudgetShare)
	start := time.Now()
	rerunLimit, rerunSpent := s.rerunBudget(phase), time.Duration(0)
	minConfirmCount := max(s.cfg.Jobs, 8)
	confirmed := 0
	limitRepeats := !strings.Contains(s.cfg.TestRun, "/")
	var skipped []*sourceResult
	var isolated []int
	for _, kill := range killConfirmationOrder(results, kills) {
		i := kill.index
		// Leave these provisional until the final settlement loop so that
		// collisions discovered later can still trigger a serial rerun.
		if s.isKillIsolated(&results[i]) {
			isolated = append(isolated, i)
			continue
		}
		explained := s.collisions.explains(results[i].accused())
		if explained && rerunSpent >= rerunLimit {
			continue // reported below
		}
		// The first few tests are confirmed even if one confirmation takes
		// longer than the budget, as with slow builds of source mutations.
		// Round zero samples distinct failure sets before any repeats.
		countReached := limitRepeats && kill.round != 0 && confirmed >= minConfirmCount
		if !explained && (countReached || (time.Since(start) >= budget && (kill.round != 0 || confirmed >= s.cfg.Jobs))) {
			skipped = append(skipped, &results[i])
			continue // a later kill may still be explained by a known collision
		}
		began := time.Now()
		if err := s.confirmKill(ctx, &results[i], job(i)); err != nil || ctx.Err() != nil {
			return err
		}
		if explained {
			rerunSpent += time.Since(began)
		} else {
			confirmed++
		}
		progress.record(results[i].finding.Status)
	}
	unchecked, err := s.findCollidingTests(ctx, skipped)
	if err != nil || ctx.Err() != nil {
		return err
	}
	// Collisions found late also cast doubt on kills that were skipped or
	// passed over earlier.
	for _, i := range isolated {
		if !s.isKillIsolated(&results[i]) {
			if rerunSpent >= rerunLimit {
				for _, test := range failingTests(&results[i]) {
					unchecked[test] = true
				}
				continue
			}
			began := time.Now()
			if err := s.confirmKill(ctx, &results[i], job(i)); err != nil || ctx.Err() != nil {
				return err
			}
			rerunSpent += time.Since(began)
		}
		progress.record(results[i].finding.Status)
	}
	for again := true; again; {
		again = false
		for _, i := range kills {
			r := &results[i]
			if r.serial || r.finding.Status != "killed" || rerunSpent >= rerunLimit || !s.collisions.explains(r.accused()) {
				continue
			}
			began := time.Now()
			if err := s.rerunSerially(ctx, r, job(i)); err != nil || ctx.Err() != nil {
				return err
			}
			rerunSpent += time.Since(began)
			again = true
		}
	}
	unconfirmed := make(map[int]bool)
	doubtful := make(map[failingTest]bool)
	explained := 0
	for _, i := range kills {
		r := &results[i]
		if r.serial || r.finding.Status != "killed" {
			continue
		}
		if s.collisions.explains(r.accused()) {
			// An unstable verdict is never saved, so the checkpoint keeps the
			// provisional kill and a later run tries again.
			r.finding.Status, r.finding.Detail = "unstable", rerunLimitDetail
			explained++
			continue
		}
		for _, test := range failingTests(r) {
			if unchecked[test] {
				unconfirmed[i], doubtful[test] = true, true
			}
		}
		// Other tests keep the verdict; those that collide do not support it.
		if tests := s.collisions.without(r.finding.Tests); len(tests) != 0 {
			r.finding.Tests = tests
		}
	}
	progress.stop()
	if explained != 0 && s.cfg.Warn != nil {
		fmt.Fprintf(s.cfg.Warn, "warning: %d kill(s) made only by tests that collide with other workers were not rerun serially within %s; they are reported as unstable, which makes the run incomplete. Pass --jobs 1, or leave the colliding tests out with --skip-test\n",
			explained, rerunLimit.Round(time.Millisecond))
	}
	if len(doubtful) != 0 && s.cfg.Warn != nil {
		fmt.Fprintf(s.cfg.Warn, "note: the failures of %d test(s) that killed mutants with --jobs %d were not confirmed serially within %s; if tests share a fixed port or file, compare with --jobs 1\n",
			len(doubtful), s.cfg.Jobs, budget.Round(time.Millisecond))
	}
	for i := range results {
		if results[i].provisional && !unconfirmed[i] {
			if err := s.settle(&results[i], job(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// selectRechecks returns the verdicts that recheckParallelResults evaluates again
// and the kills that it confirms. ok is false if there is nothing to settle: no
// other workers ran, or the campaign stops at an error.
func (s *session) selectRechecks(results []sourceResult) (inconclusive, kills []int, ok bool) {
	if s.cfg.Jobs <= 1 {
		return nil, nil, false
	}
	fresh := 0
	for i := range results {
		r := &results[i]
		if r.err != nil {
			return nil, nil, false
		}
		if r.finding.Status != "" && !r.resumed {
			fresh++
		}
		switch {
		case !r.resumed && (inconclusiveInParallel(r.finding.Status) || r.finding.Status == "error" && r.signalKilled):
			inconclusive = append(inconclusive, i)
		case r.finding.Status == "killed" && !r.timedOutKilled && (!r.resumed || r.provisional):
			kills = append(kills, i)
		}
	}
	// One evaluated candidate had no other test process to collide with, unless an
	// interrupted run left its kill behind: the baselines end before the first
	// candidate starts, and only a build ever runs next to one of them.
	if fresh < 2 {
		inconclusive = nil
		kills = slices.DeleteFunc(kills, func(i int) bool {
			if results[i].resumed {
				return false
			}
			results[i].serial = true
			return true
		})
	}
	return inconclusive, kills, true
}

// needsRecheck reports whether the recheck phase has anything to run: a parallel
// verdict to confirm, or a timeout that no serial run confirmed.
func (s *session) needsRecheck(results []sourceResult) bool {
	inconclusive, kills, _ := s.selectRechecks(results)
	return len(inconclusive)+len(kills)+s.countTimeoutRechecks(results) != 0
}

// countTimeoutRechecks counts the parallel timeouts to evaluate again serially.
func (s *session) countTimeoutRechecks(results []sourceResult) int {
	count := 0
	if s.cfg.rechecksTimeouts() && s.cfg.Jobs > 1 {
		for i := range results {
			if results[i].finding.Status == "timeout" && !results[i].resumed && !results[i].serial {
				count++
			}
		}
	}
	return count
}

// failingTest is a top-level test of a package. An empty name stands for a crash
// before any test started.
type failingTest struct{ pkg, name string }

// failingTests lists what the kill r rests on. It is never empty.
func failingTests(r *sourceResult) []failingTest {
	names := r.accused()
	if len(names) == 0 {
		names = []string{""}
	}
	tests := make([]failingTest, len(names))
	for i, name := range names {
		tests[i] = failingTest{pkg: r.failedPkg, name: name}
	}
	return tests
}

// findCollidingTests runs the tests behind the given kills on the code without a
// mutant, in as many processes at once as there are workers. A test that fails
// there collides with itself, so its failures say nothing about a mutant. The
// cost is at most one run of the selected tests per package, however many kills
// there are. It returns the tests it could not check: those it could not run, and
// those that did not finish in every process.
func (s *session) findCollidingTests(ctx context.Context, kills []*sourceResult) (map[failingTest]bool, error) {
	unchecked := make(map[failingTest]bool)
	byPackage := make(map[string][]string)
	for _, r := range kills {
		if s.collisions.explains(r.accused()) {
			continue
		}
		for _, test := range failingTests(r) {
			byPackage[test.pkg] = append(byPackage[test.pkg], test.name)
		}
	}
	for _, pkg := range slices.Sorted(maps.Keys(byPackage)) {
		names := topLevelTests(byPackage[pkg])
		skip := func(names []string) {
			for _, name := range names {
				unchecked[failingTest{pkg: pkg, name: name}] = true
			}
		}
		// A --test filter with subtests cannot be narrowed to top-level names.
		if pkg == "" || strings.Contains(s.cfg.TestRun, "/") {
			skip(names)
			continue
		}
		bin, cleanup, err := s.unmutatedTestBinary(ctx, pkg)
		if err != nil {
			return unchecked, err
		}
		if bin == nil {
			skip(names)
			continue
		}
		for _, batch := range batchTestNames(names) {
			pattern := exactTestsPattern(batch)
			for _, run := range parallel(ctx, s.cfg.Jobs, s.cfg.Jobs, func(int) commandResult {
				return s.runBinaryOptions(ctx, bin, "", "", pattern, false)
			}) {
				if run.kind == "failed" {
					s.collisions.suspect(failuresOf(run))
				}
				skip(slices.DeleteFunc(slices.Clone(batch), func(name string) bool { return finishedIn(run, name) }))
			}
		}
		cleanup()
	}
	return unchecked, nil
}

// failuresOf returns the tests that failed by themselves. A crash also ends the
// tests that were running or waiting next to the one that crashed.
func failuresOf(run commandResult) []string {
	if run.crashed {
		return run.culprits
	}
	return run.failed
}

// finishedIn reports whether a run of a test binary says anything about the
// named test: a timeout or an error does not, nor does a crash that ended the
// process before the test, or a goroutine that the test had left behind.
func finishedIn(run commandResult, name string) bool {
	if run.kind != "passed" && run.kind != "failed" {
		return false
	}
	if slices.Contains(run.leaked, name) {
		return false // its goroutine crashed after it had passed
	}
	return name == "" || slices.Contains(failuresOf(run), name) || slices.ContainsFunc([]string{"pass:", "fail:", "skip:"}, func(action string) bool {
		return slices.Contains(run.events, action+name)
	})
}

// batchTestNames splits names so that the pattern of each batch fits on a
// command line.
func batchTestNames(names []string) [][]string {
	var batches [][]string
	start, size := 0, len(exactTestsPattern(nil))
	for i, name := range names {
		added := len(regexp.QuoteMeta(name)) + len("|")
		if i > start && size+added > maxBatchPatternBytes {
			batches = append(batches, names[start:i])
			start, size = i, len(exactTestsPattern(nil))
		}
		size += added
	}
	return append(batches, names[start:])
}

// unmutatedTestBinary returns the probe binary of pkg, which runs no mutant
// unless told to, or builds an ordinary one. It returns nil if pkg has none.
func (s *session) unmutatedTestBinary(ctx context.Context, pkg string) (*consumer, func(), error) {
	for i := range s.consumers {
		if s.consumers[i].pkg == pkg {
			return &s.consumers[i], func() {}, nil
		}
	}
	at := slices.IndexFunc(s.testPackages, func(candidate target.Package) bool { return candidate.Path == pkg })
	if at < 0 {
		return nil, nil, nil
	}
	dir, err := os.MkdirTemp(s.scratch, "collision-check-")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	bin := &consumer{pkg: pkg, dir: s.testDirectory(s.testPackages[at]), binary: filepath.Join(dir, "test"+exeSuffix())}
	if ok, err := s.buildTestOptional(ctx, "", bin, 1, true); err != nil || !ok {
		cleanup()
		return nil, nil, nil // reported as unchecked
	}
	return bin, cleanup, nil
}

// rankedKill is the round-th kill of its failing tests.
type rankedKill struct{ index, round int }

// killConfirmationOrder interleaves the kills of different failing tests:
// first one kill per test, then a second one, and so on.
func killConfirmationOrder(results []sourceResult, kills []int) []rankedKill {
	rounds := make(map[string]int)
	order := make([]rankedKill, 0, len(kills))
	for _, i := range kills {
		key := results[i].failedPkg + "\x00" + strings.Join(results[i].accused(), "\x00")
		order = append(order, rankedKill{index: i, round: rounds[key]})
		rounds[key]++
	}
	slices.SortStableFunc(order, func(a, b rankedKill) int { return a.round - b.round })
	return order
}

func (s *session) serialSession() *session {
	serial := *s
	serial.cfg.Jobs = 1
	serial.workerProcs = 0
	return &serial
}

// confirmKill narrows a serial replay only after the same selection has
// passed without a mutant. Otherwise it repeats the original selection.
func (s *session) confirmKill(ctx context.Context, r *sourceResult, job recheckJob) error {
	names := r.accused()
	// A --test filter with subtests cannot be narrowed to top-level names.
	if job.confirm != nil && job.control != nil && !strings.Contains(s.cfg.TestRun, "/") && !s.collisions.explains(names) {
		_, ok := job.control(r.failedPkg, names, s.cfg.Timeout)
		if ctx.Err() != nil {
			return nil
		}
		if !ok {
			return s.rerunSerially(ctx, r, job)
		}
		narrowed := s.serialSession()
		narrowed.cfg.TestRun = exactTestsPattern(names)
		// Source replay falls back to testPatterns without a dependency
		// map. A broader pattern can disable failfast for this package.
		narrowed.resolvedTestPatterns = []string{r.failedPkg}
		confirmed := job.confirm(narrowed)
		if ctx.Err() != nil {
			return nil
		}
		if confirmed.err != nil {
			return confirmed.err
		}
		// A signal can interrupt the process after a failure was printed.
		// Only the full replay can settle this verdict.
		if confirmed.signalKilled {
			return s.rerunSerially(ctx, r, job)
		}
		if confirmed.finding.Status == "killed" && (confirmed.failedPkg == "" || confirmed.failedPkg == r.failedPkg) {
			r.serial = true
			if len(confirmed.finding.Tests) != 0 {
				r.finding.Tests = confirmed.finding.Tests
			}
			return s.settle(r, job)
		}
		// Another test may still kill this mutant, which leaves its verdict
		// unchanged, but these tests failed only because of other workers. A
		// passing run is "unstable" when it lacks the tests left out here.
		if passed := confirmed.finding; len(passed.Tests) == 0 && (checkpointVerdict(passed.Status) || passed.Status == "unstable") {
			s.collisions.suspect(r.colliders())
		}
	}
	return s.rerunSerially(ctx, r, job)
}

// exactTestsPattern selects the named top-level tests. Without names (a crash
// before any test started) it selects no test, which still runs package
// initialization and TestMain.
func exactTestsPattern(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = regexp.QuoteMeta(name)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

// A process may print a test failure before it is killed. Its exit
// cannot confirm a mutation or disprove an earlier verdict.
func (r *jobResult) rejectSignal() {
	if r.signalKilled && r.finding.Status != "error" {
		r.finding.Status = "error"
		r.finding.Detail = appendDetail(r.finding.Detail, "test process terminated by signal during replay")
	}
}

// rerunSerially evaluates the candidate again and adopts the result.
func (s *session) rerunSerially(ctx context.Context, r *sourceResult, job recheckJob) error {
	again := job.rerun(s.serialSession())
	if ctx.Err() != nil {
		return nil
	}
	if again.err != nil {
		return again.err
	}
	again.rejectSignal()
	if collided(r.finding, again.finding) {
		// A test that also fails serially is evidence against the mutant.
		s.collisions.add(slices.DeleteFunc(slices.Clone(r.colliders()), func(name string) bool {
			return slices.Contains(topLevelTests(again.finding.Tests), name)
		}), r.unattributed)
	}
	again.runs += r.runs
	again.replays += r.replays
	again.skipped = r.skipped
	again.serial = true
	*r = again
	return s.settle(r, job)
}

// collided reports whether the serial verdict is conclusive and contradicts the
// parallel one.
func collided(parallel, serial Finding) bool {
	return checkpointVerdict(serial.Status) && parallel.Status != serial.Status
}

// settle gives the verdict its regular checkpoint record.
func (s *session) settle(r *sourceResult, job recheckJob) error {
	r.provisional = false
	if s.journal == nil || !cacheableResult(r.jobResult, r.timedOutKilled) {
		return nil
	}
	return s.storeCachedFinding(job.finding, job.site, job.reached, r.finding, r.focus)
}

// dropSettledParallelKills removes provisional kills that also have a settled
// verdict, which an interrupted run can leave side by side.
func dropSettledParallelKills(saved []checkpointFinding) []checkpointFinding {
	settled := make(map[string]bool)
	for _, entry := range saved {
		if !entry.ParallelKill {
			settled[entry.ID] = true
		}
	}
	return slices.DeleteFunc(saved, func(entry checkpointFinding) bool { return entry.ParallelKill && settled[entry.ID] })
}

func consumersOf(bins []*consumer, pkg string) []*consumer {
	for _, bin := range bins {
		if bin.pkg == pkg {
			return []*consumer{bin}
		}
	}
	return bins
}

// withTestPackage narrows source runs of target to the test package that failed.
func (s *session) withTestPackage(targetPkg, testPkg string) *session {
	if testPkg == "" || !slices.Contains(s.testPkgsForTarget[targetPkg], testPkg) {
		return s
	}
	narrowed := *s
	narrowed.testPkgsForTarget = maps.Clone(s.testPkgsForTarget)
	narrowed.testPkgsForTarget[targetPkg] = []string{testPkg}
	return &narrowed
}

func (s *session) probeRecheck(ctx context.Context, job probeJob, result sourceResult, base commandResult) recheckJob {
	replay := func(ctx context.Context, s *session) sourceResult {
		return s.confirmSubprocessSurvivor(ctx, job, probeResult(s.replay(ctx, job)), base)
	}
	recheck := recheckJob{control: s.serialControl(ctx, base.inventory, nil), finding: job.finding, site: job.site, reached: job.consumers, jointly: replay,
		rerun: func(s *session) sourceResult { return replay(ctx, s) }}
	if edit, ok := s.probeSourceJob(job, result.finding); ok && result.finding.Evidence == "source-replay" {
		recheck.control = s.serialControl(ctx, base.inventory, &edit)
		recheck.confirm = func(s *session) sourceResult {
			return sourceResult{jobResult: s.withTestPackage(edit.pkgPath, result.failedPkg).runIndividualSource(ctx, edit, base)}
		}
	} else if pkgs := result.finding.Packages; len(pkgs) != 0 {
		// The replay stops at the package that kills the mutant.
		narrowed := job
		narrowed.consumers = consumersOf(job.consumers, pkgs[len(pkgs)-1])
		recheck.confirm = func(s *session) sourceResult { return probeResult(s.replay(ctx, narrowed)) }
	}
	return recheck
}

func (s *session) sourceRecheck(ctx context.Context, job sourceJob, reached [][]*consumer, result sourceResult, base commandResult) recheckJob {
	runSource := func(s *session) sourceResult { return s.runSourceCounted(ctx, job, base) }
	recheck := recheckJob{control: s.serialControl(ctx, base.inventory, &job), finding: job.finding, rerun: runSource}
	recheck.jointly = func(ctx context.Context, s *session) sourceResult {
		return s.runSourceCounted(ctx, job, base)
	}
	recheck.confirm = func(s *session) sourceResult {
		return sourceResult{jobResult: s.withTestPackage(job.pkgPath, result.failedPkg).runIndividualSource(ctx, job, base)}
	}
	if job.edit == nil || job.edit.Site == nil {
		return recheck
	}
	recheck.site, recheck.reached = job.edit.Site, reached[job.edit.Site.ID]
	recheck.jointly = func(ctx context.Context, s *session) sourceResult {
		return s.runSourceComparison(ctx, job, recheck.reached, base)
	}
	recheck.rerun = func(s *session) sourceResult { return recheck.jointly(ctx, s) }
	if pkgs := result.finding.Packages; result.finding.Evidence == "replayed" && len(pkgs) != 0 {
		recheck.control = s.serialControl(ctx, base.inventory, nil)
		recheck.confirm = func(s *session) sourceResult {
			// A probe survivor can still need a source replay for subprocess tests.
			confirmed := s.withTestPackage(job.pkgPath, result.failedPkg).runSourceComparison(ctx, job, consumersOf(recheck.reached, pkgs[len(pkgs)-1]), base)
			if confirmed.finding.Evidence == "source-replay" {
				// The binary control did not cover this change of execution mode.
				return sourceResult{jobResult: jobResult{err: confirmed.err}}
			}
			return confirmed
		}
	}
	return recheck
}
