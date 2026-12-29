package campaign

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

// The limit of a test package follows from the duration of all its tests, so one fast
// test that hangs because of a mutant used to wait for the slow tests next to it, once
// among other workers and once more alone. Two steps shorten this:
//
//   - In the parallel phase, hangWatch stops a run as soon as one test exceeds the limit
//     derived from its own baseline duration. This only makes the mutant a timeout, and
//     every timeout is evaluated again without other workers.
//   - There, only the tests that hung run first (focusedRun). If they exceed their limit
//     again, the timeout is confirmed. Any other outcome decides nothing, and the whole
//     package runs with its own limit as before.
//
// A test can also hang alone because it needs another test before it, and it can take long
// alone because it sets up what an earlier test had set up in the baseline. The mutant is
// to blame only if the same tests pass alone without it, so a control run has to show that
// first, and its duration counts for the limit.

// adaptiveTimeout is the limit for tests that take the given time in the baseline.
func adaptiveTimeout(baseline time.Duration) time.Duration {
	return 5*time.Second + 5*baseline
}

// testID names a test. pkg is empty in the output of a test binary.
type testID struct{ pkg, name string }

// testClock measures how long a test has been running, without the time it waited in
// t.Parallel.
type testClock struct {
	since  time.Time
	active time.Duration
	paused bool
	// reported is set once the result was printed. go test -json holds back the event
	// for it until there is more output, which another test that hangs never causes.
	reported bool
}

// noteTestAction updates the clock of a test at a run, pause, cont, pass, skip or fail
// event. elapsed is what the event reports, if anything.
func (o *commandOutput) noteTestAction(pkg, test, action string, at time.Time, elapsed *float64) {
	id := testID{pkg, test}
	clock := o.testClocks[id]
	switch action {
	case "run":
		if o.testClocks == nil {
			o.testClocks = make(map[testID]*testClock)
		}
		o.testClocks[id] = &testClock{since: at}
		o.watch.started(id)
	case "pause":
		if clock != nil && !clock.paused {
			clock.active, clock.paused = clock.active+at.Sub(clock.since), true
		}
		o.watch.ended(id)
	case "cont":
		if clock != nil && clock.paused {
			clock.since, clock.paused = at, false
			o.watch.started(id)
		}
	case "pass", "skip", "fail":
		o.watch.ended(id)
		if clock == nil {
			return
		}
		delete(o.testClocks, id)
		if elapsed == nil || *elapsed < 0 || strings.Contains(test, "/") {
			return
		}
		if !clock.paused {
			clock.active += at.Sub(clock.since)
		}
		if o.testElapsed == nil {
			o.testElapsed = make(map[string]map[string]time.Duration)
		}
		if o.testElapsed[pkg] == nil {
			o.testElapsed[pkg] = make(map[string]time.Duration)
		}
		// The reported time leaves out parallel subtests, for which the test waited. A
		// package and its external tests can both have a test of this name.
		o.testElapsed[pkg][test] += max(clock.active, time.Duration(*elapsed*float64(time.Second)))
	}
}

// hangingTests returns the sorted names of the tests of pkg that were running when the
// output ended. It leaves out tests that waited in t.Parallel, even if there is no other,
// and tests that waited for a subtest in the list.
func (o *commandOutput) hangingTests(pkg string) []string {
	var running []string
	for id, clock := range o.testClocks {
		if id.pkg == pkg && !clock.paused && !clock.reported {
			running = append(running, id.name)
		}
	}
	names := slices.DeleteFunc(slices.Clone(running), func(name string) bool {
		return slices.ContainsFunc(running, func(other string) bool { return strings.HasPrefix(other, name+"/") })
	})
	slices.Sort(names)
	return names
}

// hangingIn returns what kept the test id from ending: its running subtests, or itself.
// Other tests that ran next to it did not exceed a limit.
func (o *commandOutput) hangingIn(id testID) []string {
	names := slices.DeleteFunc(o.hangingTests(id.pkg), func(name string) bool {
		return name != id.name && !strings.HasPrefix(name, id.name+"/")
	})
	if len(names) == 0 {
		return []string{id.name}
	}
	return names
}

// noteReport stops the clock of a test whose output says that it is over.
func (o *commandOutput) noteReport(id testID, line string) {
	clock := o.testClocks[id]
	if clock == nil || !strings.HasPrefix(line, "--- ") {
		return
	}
	for _, status := range []string{"PASS", "SKIP", "FAIL"} {
		if strings.HasPrefix(line, "--- "+status+": "+id.name+" (") {
			clock.reported = true
			o.watch.ended(id)
		}
	}
}

const limitPanicPrefix = "panic: test timed out after "

// limitPanic is the report of a test binary that used up -test.timeout.
type limitPanic struct {
	limit string
	after time.Duration // since the tests of the package started, without the build
}

func (o *commandOutput) noteLimitPanic(pkg, line string, after time.Duration) {
	if o.limitPanics == nil {
		o.limitPanics = make(map[string]limitPanic)
	}
	o.limitPanics[pkg] = limitPanic{strings.TrimSpace(strings.TrimPrefix(line, limitPanicPrefix)), after}
}

// usedUp reports whether the tests of pkg ran until the limit. The report of a nested
// go test does not count: it names another limit, or comes before this one is over. pkg
// is empty for a test binary.
func (r *commandResult) usedUp(pkg string, limit time.Duration) bool {
	report, ok := r.limitPanics[pkg]
	return ok && report.limit == limit.String() && report.after >= limit
}

// timeoutWait returns how long the tests that timed out ran. It is 0 if none started.
func (o *commandOutput) timeoutWait(elapsed time.Duration, observed map[string]time.Duration) time.Duration {
	if o.direct {
		return elapsed
	}
	var wait time.Duration
	for pkg := range o.timedOutPkgs {
		wait = max(wait, observed[pkg])
	}
	return min(wait, elapsed)
}

// noteWorkDir remembers the build directory that go test -work prints before it runs
// anything. text is the output in line.
func (o *commandOutput) noteWorkDir(text, line string) {
	if dir, ok := strings.CutPrefix(text, "WORK="); ok && o.workDir == "" && len(o.startedPkgs) == 0 {
		o.workDir, o.workLine = strings.TrimSpace(dir), line
	}
}

// detail returns the end of the output, without the line of -work, which this tool asked
// for and which differs in every run.
func (o *commandOutput) detail() string {
	text := o.tail.String()
	if o.workLine != "" {
		text = strings.Replace(text, o.workLine+"\n", "", 1)
	}
	return strings.TrimSpace(text)
}

// removeGoWorkDir removes the build directory of a go command, but only if it is one:
// go-build and a number, right below the directory for temporary files.
func (s *session) removeGoWorkDir(dir string) {
	parent := s.env.GOTMPDIR
	if parent == "" {
		parent = os.TempDir()
	}
	if !filepath.IsAbs(parent) {
		parent = filepath.Join(s.cfg.Dir, parent)
	}
	number, ok := strings.CutPrefix(filepath.Base(dir), "go-build")
	if !ok || number == "" || strings.Trim(number, "0123456789") != "" || filepath.Dir(dir) != filepath.Clean(parent) {
		return
	}
	_ = os.RemoveAll(dir)
}

// allHangingTests returns the hanging tests of the packages that exceeded the limit, or,
// if no package is known to have done so, of all that did not end.
func (o *commandOutput) allHangingTests() []string {
	if o.direct {
		return o.hangingTests("")
	}
	pkgs := make(map[string]bool)
	for id := range o.testClocks {
		if o.timedOutPkgs[id.pkg] || len(o.timedOutPkgs) == 0 {
			pkgs[id.pkg] = true
		}
	}
	var names []string
	for pkg := range pkgs {
		names = append(names, o.hangingTests(pkg)...)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// hangWatch stops a run once a test exceeds the limit of its own. A nil watch does
// nothing.
type hangWatch struct {
	limit func(testID) (time.Duration, bool)
	stop  context.CancelFunc

	mu     sync.Mutex
	timers map[testID]*time.Timer
	closed bool
	hung   *testID
}

func (w *hangWatch) started(id testID) {
	if w == nil {
		return
	}
	limit, ok := w.limit(id)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	if w.timers == nil {
		w.timers = make(map[testID]*time.Timer)
	}
	if old := w.timers[id]; old != nil {
		old.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(limit, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.closed || w.timers[id] != timer {
			return // the test ended while the timer fired
		}
		w.closed, w.hung = true, &id
		w.stop()
	})
	w.timers[id] = timer
}

func (w *hangWatch) ended(id testID) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if timer := w.timers[id]; timer != nil {
		timer.Stop()
		delete(w.timers, id)
	}
}

// close ends the watch and returns the test it stopped the run for, or nil.
func (w *hangWatch) close() *testID {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	for _, timer := range w.timers {
		timer.Stop()
	}
	return w.hung
}

// newHangWatch returns a watch for one run of a mutant, or nil if this session has none.
// binary is the package of a test binary, whose output does not name it.
func (s *session) newHangWatch(binary string) *hangWatch {
	if !s.watchTests {
		return nil
	}
	return &hangWatch{limit: func(id testID) (time.Duration, bool) {
		if id.pkg == "" {
			id.pkg = binary
		}
		elapsed, ok := s.testElapsed[id.pkg][id.name]
		limit := adaptiveTimeout(elapsed)
		return limit, ok && limit < s.cfg.Timeout
	}}
}

// shortensLimits reports whether the limits of single tests apply: a run they stop is
// only a reason to evaluate the mutant again, so something has to do that, and they never
// undercut a limit that the user chose.
func (s *session) shortensLimits() bool {
	return !s.explicitTimeout && s.cfg.Jobs > 1 && s.cfg.rechecksTimeouts()
}

// watchingHangs returns the session for a parallel phase.
func (s *session) watchingHangs() *session {
	watching := *s
	watching.watchTests = s.shortensLimits()
	return &watching
}

// killByTimeout turns a confirmed timeout into a kill by the tests that hung.
func (f *Finding) killByTimeout() {
	f.Status, f.Detail = "killed", timeoutKillDetail
	if len(f.Tests) != 0 {
		f.Detail += hangingDetail + summarizeList(f.Tests, 3) + ")"
	}
}

// exceeded reports whether a run that timed out used up its limit. A nested go test can
// print the same message early.
func (r *commandResult) exceeded(limit time.Duration) bool {
	return r.kind == "timeout" && (r.stoppedHung || r.elapsed+limit/10 >= limit)
}

// focusedRun selects the tests that hung for the first run of a serial recheck.
type focusedRun struct {
	pkg     string
	pattern string
	limit   time.Duration
	// source is set if the timeout came from a source edit instead of a probe.
	source bool
}

// savedFocus is a focusedRun in the checkpoint.
type savedFocus struct {
	Package string        `json:"package"`
	Pattern string        `json:"pattern"`
	Limit   time.Duration `json:"limit"`
}

func (f *focusedRun) saved() *savedFocus {
	if f == nil {
		return nil
	}
	return &savedFocus{f.pkg, f.pattern, f.limit}
}

func (f *savedFocus) run() *focusedRun {
	if f == nil || f.Package == "" || f.Pattern == "" || f.Limit <= 0 {
		return nil
	}
	return &focusedRun{pkg: f.Package, pattern: f.Pattern, limit: f.Limit}
}

// focusedOn returns the session in which a source edit has to exceed the same limit as the
// probe whose timeout focus confirmed. Without a focus the whole package decides.
func (s *session) focusedOn(focus *focusedRun) *session {
	if focus == nil {
		return s
	}
	focused, source := *s, *focus
	source.source = true
	focused.focus = &source
	return &focused
}

// narrow returns the session for the focused run.
func (f *focusedRun) narrow(s *session) *session {
	narrowed := *s
	narrowed.cfg.TestRun, narrowed.cfg.Timeout = f.pattern, f.limit
	narrowed.focus = nil
	return &narrowed
}

// focusControl runs the named tests without a mutant and returns the duration. ok is
// false if they do not pass alone within the limit as they did in the baseline.
type focusControl func(pkg string, names []string, limit time.Duration) (elapsed time.Duration, ok bool)

// focusOn plans the focused run for a timeout of the parallel phase. It returns nil if
// only a run of the whole package can decide.
func (s *session) focusOn(r jobResult, inventory map[string][]string, control focusControl) *focusedRun {
	names := topLevelTests(r.finding.Tests)
	if s.explicitTimeout {
		return nil // the user chose the limit that decides
	}
	// A --test filter with subtests cannot be narrowed to top-level names.
	if r.timedOutPkg == "" || len(names) == 0 || len(s.virtualDirs) != 0 || strings.Contains(s.cfg.TestRun, "/") {
		return nil
	}
	if len(names) >= len(topLevelTests(testsOf(inventory[r.timedOutPkg]))) {
		return nil
	}
	var total time.Duration
	for _, name := range names {
		elapsed, ok := s.testElapsed[r.timedOutPkg][name]
		if !ok {
			return nil
		}
		total += elapsed
	}
	limit := adaptiveTimeout(total)
	if limit >= s.cfg.Timeout {
		return nil // no faster than the whole package
	}
	alone, ok := control(r.timedOutPkg, names, limit)
	if !ok {
		return nil
	}
	if limit = adaptiveTimeout(max(total, alone)); limit >= s.cfg.Timeout {
		return nil
	}
	return &focusedRun{pkg: r.timedOutPkg, pattern: exactTestsPattern(names), limit: limit, source: r.finding.Evidence == "source-replay"}
}

// testsOf returns the names of the tests that started in an inventory.
func testsOf(inventory []string) []string {
	var names []string
	for _, event := range inventory {
		if name, ok := strings.CutPrefix(event, "run:"); ok {
			names = append(names, name)
		}
	}
	return names
}

// inventoryOf returns the events of the named top-level tests and their subtests.
func inventoryOf(inventory, names []string) []string {
	return slices.DeleteFunc(slices.Clone(inventory), func(event string) bool {
		_, test, _ := strings.Cut(event, ":")
		top, _, _ := strings.Cut(test, "/")
		return !slices.Contains(names, top)
	})
}

// focusControls remembers control runs, which many mutants share.
type focusControls struct {
	binaries map[string]*consumer
	results  map[string]controlResult
}

type controlResult struct {
	elapsed time.Duration
	ok      bool
}

// serialRecheck returns the session that evaluates the timeout r without other workers.
// It is not safe for concurrent use.
func (s *session) serialRecheck(ctx context.Context, r jobResult, inventory map[string][]string, source *sourceJob) *session {
	serial := s.serialSession()
	if r.finding.Evidence != "source-replay" {
		source = nil
	}
	control := s.serialControl(ctx, inventory, source)
	serial.focus = s.focusOn(r, inventory, control)
	// The measured control may have lengthened the adaptive timeout.
	if f := serial.focus; f != nil {
		if _, ok := control(f.pkg, topLevelTests(r.finding.Tests), f.limit); !ok {
			serial.focus = nil
		}
	}
	return serial
}

// serialControl is shared by serial kill and timeout rechecks. A control that
// skipped a test or ran different subtests cannot justify a narrower replay.
func (s *session) serialControl(ctx context.Context, inventory map[string][]string, source *sourceJob) focusControl {
	return func(pkg string, names []string, limit time.Duration) (time.Duration, bool) {
		if pkg == "" || len(s.virtualDirs) != 0 {
			return 0, false
		}
		pattern := exactTestsPattern(names)
		failfast := s.useFailfast(pkg)
		var path string
		var propagate bool
		if source != nil {
			failfast = s.useFailfastForPatterns([]string{pkg})
			propagate = s.subprocessTestedPkgs[source.pkgPath]
			switch {
			case source.edit == nil:
				path = source.replacement.Path
			case propagate || len(s.testOverlays) != 0 || source.pkgPath == "":
				path = source.edit.File
			default:
				// Plain edits overlay the original bytes. No child build can
				// observe which file of this package carried the overlay.
				path = "package:" + source.pkgPath
			}
		}
		key := fmt.Sprintf("%s\x00%s\x00%t\x00%d\x00%t\x00%t\x00%s", pkg, pattern, failfast, limit, source != nil, propagate, path)
		if known, ok := s.controls.results[key]; ok {
			return known.elapsed, known.ok
		}
		expected := inventoryOf(inventory[pkg], names)
		for _, name := range names {
			if !slices.Contains(expected, "pass:"+name) {
				return 0, false
			}
		}
		alone := s.serialSession()
		alone.cfg.Timeout = limit
		alone.cfg.TestRun = pattern
		var result controlResult
		if source != nil {
			result = alone.sourceControl(ctx, *source, pkg, expected)
		} else {
			bin, known := s.controls.binaries[pkg]
			if !known {
				// The campaign owns the scratch directory and the binary.
				bin, _, _ = s.unmutatedTestBinary(ctx, pkg)
				s.controls.binaries[pkg] = bin
			}
			if bin == nil {
				return 0, false
			}
			run := alone.runBinaryOptions(ctx, bin, "", "", pattern, failfast)
			result = controlResult{run.elapsed, run.kind == "passed" && !run.signalKilled && sameInventory(run.events, expected)}
		}
		s.controls.results[key] = result
		return result.elapsed, result.ok
	}
}

// Match the source replay's go test flags, overlay and child-build
// environment, replacing the edited file with its original contents.
func (s *session) sourceControl(ctx context.Context, job sourceJob, pkg string, expected []string) controlResult {
	dir, err := os.MkdirTemp(s.scratch, "source-control-")
	if err != nil {
		return controlResult{}
	}
	defer os.RemoveAll(dir)
	files := s.testOverlays
	if job.edit != nil {
		files = slices.Concat(files, []target.Replacement{{Path: job.edit.File, Data: job.source}})
	} else if path := job.replacement.Path; path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return controlResult{}
		}
		files = slices.Concat(files, []target.Replacement{{Path: path, Data: data}})
	}
	overlay, err := makeOverlay(dir, files)
	if err != nil {
		return controlResult{}
	}
	serial := s.individualSession()
	serial.propagateOverlay = s.subprocessTestedPkgs[job.pkgPath]
	run := serial.runWithInfraRetries(ctx, "source control", func() commandResult { return serial.goTestMutant(ctx, overlay, pkg) })
	return controlResult{run.pkgElapsed[pkg], run.kind == "passed" && !run.signalKilled && run.packages[pkg] == "pass" && sameInventory(run.inventory[pkg], expected)}
}

// replayFocused runs only the tests that hung, if this session has such a focus. ran is
// false if there was nothing to run, and confirmed is true if the tests exceeded their
// limit with the mutant switched on. Every other outcome means nothing.
func (s *session) replayFocused(job probeJob, replay func(*session, *consumer) (commandResult, uint64, error)) (run commandResult, confirmed bool, err error) {
	if s.focus == nil || s.focus.source {
		return commandResult{}, false, nil
	}
	at := slices.IndexFunc(job.consumers, func(bin *consumer) bool { return bin.pkg == s.focus.pkg })
	if at < 0 {
		return commandResult{}, false, nil
	}
	run, flags, err := replay(s.focus.narrow(s), job.consumers[at])
	return run, err == nil && !run.signalKilled && run.kind == "timeout" && (run.deadlineExceeded || run.usedUp("", s.focus.limit)) && flags&24 == 24, err
}

// goTestFocused does the same for a source edit. runs is the number of runs.
func (s *session) goTestFocused(ctx context.Context, overlay string, selected []string) (run commandResult, runs int, confirmed bool) {
	if s.focus == nil || len(selected) != 0 && !slices.Contains(selected, s.focus.pkg) {
		return commandResult{}, 0, false
	}
	run = s.focus.narrow(s).goTestMutant(ctx, overlay, s.focus.pkg)
	return run, 1, !run.signalKilled && run.kind == "timeout" && run.testTimedOut && run.usedUp(s.focus.pkg, s.focus.limit)
}

// A note about timeouts needs at least this much waiting, and this share of the run.
const (
	minNotedWait   = 10 * time.Second
	notedWaitShare = 0.3
)

// timeoutWaits collects when runs were waiting for a timeout.
type timeoutWaits struct {
	mu    sync.Mutex
	spans []waitSpan
}

type waitSpan struct{ from, to time.Time }

func (w *timeoutWaits) add(from, to time.Time) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.spans = append(w.spans, waitSpan{from, to})
}

// total is the time during which at least one run waited. Runs of parallel workers
// overlap.
func (w *timeoutWaits) total() time.Duration {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	spans := slices.SortedFunc(slices.Values(w.spans), func(a, b waitSpan) int { return a.from.Compare(b.from) })
	var total time.Duration
	var end time.Time
	for _, span := range spans {
		if span.from.Before(end) {
			span.from = end
		}
		if span.to.After(span.from) {
			total, end = total+span.to.Sub(span.from), span.to
		}
	}
	return total
}

// timeoutNote returns the line that suggests --timeout, or "" if waiting for timeouts did
// not take a large share of the run.
func timeoutNote(waited, total, limit time.Duration, explicit, shortened bool) string {
	if waited < minNotedWait || float64(waited) < notedWaitShare*float64(total) {
		return ""
	}
	round := func(d time.Duration) time.Duration { return d.Round(100 * time.Millisecond) }
	origin := "adaptive"
	switch {
	case explicit:
		origin = "from --timeout"
	case shortened:
		origin += ", and shorter for single tests that hang"
	}
	return fmt.Sprintf("note: waiting for timeouts took %s of %s (limit %s per test package, %s); pass a lower --timeout that the tests still meet to shorten this",
		round(waited), round(total), round(limit), origin)
}

func (s *session) noteTimeoutWaits(total time.Duration) {
	if s.cfg.Warn == nil {
		return
	}
	if note := timeoutNote(s.timeoutWaits.total(), total, s.cfg.Timeout, s.explicitTimeout, s.shortensLimits()); note != "" {
		fmt.Fprintln(s.cfg.Warn, note)
	}
}
