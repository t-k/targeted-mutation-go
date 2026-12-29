package campaign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

type goEnvironment struct {
	GOROOT, GOOS, GOARCH, GOFLAGS string
	GOVERSION, GOWORK, GOMOD      string
	GOCACHE, GOTMPDIR, GOMODCACHE string
	GOAMD64                       string
}

type killGraceOutcome struct {
	mu           sync.Mutex
	cancelRan    bool
	cleanupDone  bool
	graceExited  bool
	forcedKill   bool
	graceUnknown bool
	// platform holds OS-specific tracking state for the running command
	// (the Job Object on Windows); unused on Unix.
	platform        any
	leaderExitTime  time.Time
	leaderCtxErr    error
	leaderParentErr error
}

type commandResult struct {
	rawSignalDetail    string
	kind               string
	detail             string
	failed             []string
	tests              []string
	events             []string
	inventory          map[string][]string
	packages           map[string]string
	startedPkgs        map[string]bool
	timedOutPkgs       map[string]bool
	pkgElapsed         map[string]time.Duration
	pkgObservedElapsed map[string]time.Duration
	pkgFailedTests     map[string][]string
	pkgFailureLines    map[string][]string
	pkgPanicLines      map[string][]string
	inflight           []string
	inflightByPkg      map[string][]string
	diagnostics        []compilerDiagnostic
	moreDiagnostics    bool
	failedBuilds       map[string]bool
	elapsed            time.Duration
	maxTestElapsed     time.Duration
	hasTestElapsed     bool
	deadlineExceeded   bool
	testTimedOut       bool
	// hanging are the tests that were running when a run timed out.
	hanging []string
	// stoppedHung is set if hangWatch ended the run, which then counts as a timeout.
	stoppedHung bool
	// limitPanics holds, for each package, the last report of a test binary that ended
	// at its limit. A nested go test can print one as well.
	limitPanics map[string]limitPanic
	// timeoutWait is how long the tests that timed out ran, without the build.
	timeoutWait time.Duration
	// workDir is the build directory that go test -work leaves behind.
	workDir string
	// testElapsed holds the duration of the top-level tests of each package.
	testElapsed map[string]map[string]time.Duration
	crashed     bool
	// culprits are the top-level tests a crash can be traced to. failed then
	// lists every unfinished test, most of which only waited for their turn.
	culprits []string
	// leaked are tests that were over when a goroutine they had started crashed.
	leaked      []string
	crashReason string
	// initPanics lists the package initializers on the stack of a panic that
	// ended a test binary before any of its tests started.
	initPanics     []string
	preTestFailed  bool
	graceExited    bool
	forcedKill     bool
	graceUnknown   bool
	exitCode       int
	signalKilled   bool
	abnormalExit   bool
	abnormalReason string
}

func environment(ctx context.Context, dir string) (goEnvironment, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOROOT", "GOOS", "GOARCH", "GOFLAGS", "GOVERSION", "GOWORK", "GOMOD", "GOCACHE", "GOTMPDIR", "GOMODCACHE", "GOAMD64")
	cmd.Dir = dir
	outcome := configureProcess(cmd)
	out, err := outputWithCleanup(ctx, cmd, 0, outcome)
	var env goEnvironment
	if err != nil {
		return env, fmt.Errorf("go env: %w", err)
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return env, fmt.Errorf("decode go env: %w", err)
	}
	if env.GOOS != runtime.GOOS || env.GOARCH != runtime.GOARCH {
		return env, fmt.Errorf("target GOOS/GOARCH is %s/%s, test binaries must run locally on %s/%s",
			env.GOOS, env.GOARCH, runtime.GOOS, runtime.GOARCH)
	}
	if env.GOOS != "linux" && env.GOOS != "darwin" && env.GOOS != "windows" {
		return env, fmt.Errorf("native probe execution requires Linux, macOS, or Windows")
	}
	if err := checkGoFlags(env.GOFLAGS); err != nil {
		return env, err
	}
	return env, nil
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func checkGoFlags(raw string) error {
	for raw = strings.TrimSpace(raw); raw != ""; raw = strings.TrimSpace(raw) {
		var flag string
		if quote := raw[0]; quote == '\'' || quote == '"' {
			var found bool
			flag, raw, found = strings.Cut(raw[1:], string(quote))
			if !found {
				return fmt.Errorf("GOFLAGS contains an unterminated quote")
			}
		} else {
			end := strings.IndexAny(raw, " \t\r\n")
			if end < 0 {
				end = len(raw)
			}
			flag, raw = raw[:end], raw[end:]
		}
		name, value, _ := strings.Cut(flag, "=")
		switch strings.TrimLeft(name, "-") {
		case "a", "asan", "buildvcs", "msan", "p", "race", "tags", "trimpath":
			continue
		case "mod":
			if value == "readonly" || value == "vendor" {
				continue
			}
		}
		return fmt.Errorf("GOFLAGS option %q is not supported in a mutation campaign", name)
	}
	return nil
}

const rapidNoFailFileEnv = "RAPID_NOFAILFILE"

func envKeyLookup(key string, caseInsensitive bool) string {
	if caseInsensitive {
		return strings.ToUpper(key)
	}
	return key
}

func cleanEnvFrom(base []string, caseInsensitive bool, overrides ...string) []string {
	remove := map[string]bool{
		envKeyLookup("TMT_GO_TRACE", caseInsensitive):           true,
		envKeyLookup("TMT_GO_MUTATION", caseInsensitive):        true,
		envKeyLookup("TMT_GO_BATCH_MUTANT", caseInsensitive):    true,
		envKeyLookup(sourceWitnessEnvironment, caseInsensitive): true,
	}
	for _, value := range overrides {
		key, _, _ := strings.Cut(value, "=")
		remove[envKeyLookup(key, caseInsensitive)] = true
	}
	values := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if !remove[envKeyLookup(key, caseInsensitive)] {
			values = append(values, entry)
		}
	}
	return append(values, overrides...)
}

func cleanEnv(overrides ...string) []string {
	return cleanEnvFrom(os.Environ(), runtime.GOOS == "windows", overrides...)
}

// testEnvFrom returns a cleaned environment for executing Go tests.
// Unless the caller already set RAPID_NOFAILFILE, it defaults to
// RAPID_NOFAILFILE=true so pgregory.net/rapid does not leave .fail files
// under testdata/rapid/ when mutants intentionally cause property tests to fail.
func testEnvFrom(base []string, caseInsensitive bool, overrides ...string) []string {
	values := cleanEnvFrom(base, caseInsensitive, overrides...)
	target := envKeyLookup(rapidNoFailFileEnv, caseInsensitive)
	for _, entry := range values {
		key, _, _ := strings.Cut(entry, "=")
		if envKeyLookup(key, caseInsensitive) == target {
			return values
		}
	}
	return append(values, rapidNoFailFileEnv+"=true")
}

func testEnv(overrides ...string) []string {
	return testEnvFrom(os.Environ(), runtime.GOOS == "windows", overrides...)
}

func (s *session) workerEnv(overrides ...string) []string {
	if s.workerProcs > 0 {
		overrides = append([]string{"GOMAXPROCS=" + strconv.Itoa(s.workerProcs)}, overrides...)
	}
	return cleanEnv(overrides...)
}

func binaryEnv(env goEnvironment, trace, mutation string) []string {
	return testEnv("PATH="+filepath.Join(env.GOROOT, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMT_GO_TRACE="+trace, "TMT_GO_MUTATION="+mutation)
}

// networkNoneScrubbedEnv lists variables removed from a test process's
// environment under --network none. On macOS the sandbox shares the host
// loopback, so an inherited proxy variable pointing at a local proxy would
// relay traffic outside; container-engine and session-bus endpoints let a test
// ask a host daemon to reach the network on its behalf. Keys are compared
// case-insensitively because tools read both HTTP_PROXY and http_proxy.
var networkNoneScrubbedEnv = map[string]bool{
	"HTTP_PROXY":               true,
	"HTTPS_PROXY":              true,
	"ALL_PROXY":                true,
	"NO_PROXY":                 true,
	"FTP_PROXY":                true,
	"DOCKER_HOST":              true,
	"CONTAINER_HOST":           true,
	"DBUS_SESSION_BUS_ADDRESS": true,
}

// isolatedCommandEnv returns the environment for a test command, scrubbed for
// --network none when isolateNetwork is set. It does not change cleanEnvFrom,
// so environment fingerprints computed from cleanEnv are unaffected.
func isolatedCommandEnv(env []string, isolateNetwork, caseInsensitive bool) []string {
	if !isolateNetwork {
		return env
	}
	values := make([]string, 0, len(env)+1)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if networkNoneScrubbedEnv[strings.ToUpper(key)] {
			continue
		}
		values = append(values, entry)
	}
	return networkNoneExtraEnv(values, caseInsensitive)
}

func runCommand(ctx context.Context, limit time.Duration, dir string, env []string, path string, args ...string) commandResult {
	return runCommandGrace(ctx, limit, defaultKillGrace, dir, env, path, args...)
}

func runCommandGrace(ctx context.Context, limit, grace time.Duration, dir string, env []string, path string, args ...string) commandResult {
	return runCommandIsolated(ctx, limit, grace, false, dir, env, path, args...)
}

func runCommandIsolated(ctx context.Context, limit, grace time.Duration, isolateNetwork bool, dir string, env []string, path string, args ...string) commandResult {
	return runCommandWatched(ctx, limit, grace, isolateNetwork, nil, dir, env, path, args...)
}

// runCommandWatched runs a command that watch may stop early because of a hanging test.
func runCommandWatched(ctx context.Context, limit, grace time.Duration, isolateNetwork bool, watch *hangWatch, dir string, env []string, path string, args ...string) commandResult {
	parentCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	direct := filepath.IsAbs(path)
	execPath, execArgs := path, args
	if isolateNetwork {
		execPath, execArgs = wrapNetworkNone(path, args)
	}
	cmd := exec.CommandContext(ctx, execPath, execArgs...)
	cmd.Dir = dir
	cmd.Env = append(isolatedCommandEnv(env, isolateNetwork, runtime.GOOS == "windows"), "PWD="+dir)
	output := commandOutput{direct: direct, watch: watch, began: time.Now()}
	if watch != nil {
		watch.stop = cancel
	}
	cmd.Stdout, cmd.Stderr = &output, &output
	var outcome killGraceOutcome
	configureProcessGraceWithOutcome(cmd, grace, &outcome)
	start := time.Now()
	err := runCmdWithCleanup(ctx, parentCtx, cmd, grace, &outcome)
	endTime := time.Now()
	hung := watch.close()
	runCtxErr := ctx.Err()
	parentCtxErr := parentCtx.Err()
	outcome.mu.Lock()
	if !outcome.leaderExitTime.IsZero() {
		endTime = outcome.leaderExitTime
		runCtxErr = outcome.leaderCtxErr
		parentCtxErr = outcome.leaderParentErr
	}
	cancelRan := outcome.cancelRan
	graceExited := outcome.graceExited
	forcedKill := outcome.forcedKill
	graceUnknown := outcome.graceUnknown
	outcome.mu.Unlock()
	elapsed := endTime.Sub(start)
	if errors.Is(err, exec.ErrWaitDelay) && runCtxErr == nil && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	output.finish()
	output.resolvePendingSignals()
	stoppedHung := hung != nil && runCtxErr == context.Canceled && parentCtxErr == nil
	if stoppedHung {
		output.noteTimeout(hung.pkg)
	}
	deadlineExceeded := stoppedHung || runCtxErr == context.DeadlineExceeded && parentCtxErr == nil
	testTimedOut := output.timedOut && !output.buildFailed
	exitCode := 0
	// Cancellation can itself produce a signaled wait status. Keep independent
	// evidence from go test, including a child killed before our deadline.
	stoppedByUs := deadlineExceeded && cancelRan
	signalKilled := output.signalKilled
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
		if exitCode < 0 && !stoppedByUs {
			status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
			signalKilled = signalKilled || !output.crashed || ok && status.Signal() == syscall.SIGKILL
		}
	}
	observedEnd := endTime
	if deadlineExceeded && limit > 0 {
		if deadline := start.Add(limit); observedEnd.After(deadline) {
			observedEnd = deadline
		}
	}
	inflightByPkg := output.allInflightByPkg()
	inflight := output.inflightTests()
	pkgObservedElapsed := output.observedElapsed(observedEnd)
	result := commandResult{detail: output.detail(), workDir: output.workDir, limitPanics: output.limitPanics, failed: output.failed, tests: output.tests, events: output.events, inventory: output.inventory, packages: output.packages,
		startedPkgs: output.startedPkgs, timedOutPkgs: output.timedOutPkgs, pkgElapsed: output.pkgElapsed, pkgObservedElapsed: pkgObservedElapsed, pkgFailedTests: output.pkgFailedTests, pkgFailureLines: output.pkgFailureLines, pkgPanicLines: output.pkgPanicLines, inflight: inflight, inflightByPkg: inflightByPkg,
		initPanics: output.preTestInitPanics(), diagnostics: output.diagnostics, moreDiagnostics: output.moreDiagnostics, failedBuilds: output.failedBuilds, elapsed: elapsed, maxTestElapsed: output.maxTestElapsed, hasTestElapsed: output.hasTestElapsed, deadlineExceeded: deadlineExceeded, testTimedOut: testTimedOut, stoppedHung: stoppedHung, testElapsed: output.testElapsed,
		graceExited: graceExited, forcedKill: forcedKill, graceUnknown: graceUnknown, exitCode: exitCode, signalKilled: signalKilled}
	classifyCommandResult(&result, err, &output, deadlineExceeded, testTimedOut, runCtxErr, exitCode)
	if result.kind == "timeout" {
		result.timeoutWait = output.timeoutWait(elapsed, pkgObservedElapsed)
		if stoppedHung {
			result.hanging = output.hangingIn(*hung)
		} else {
			result.hanging = output.allHangingTests()
		}
	}
	return result
}

func classifyCommandResult(result *commandResult, err error, output *commandOutput, deadlineExceeded, testTimedOut bool, runCtxErr error, exitCode int) {
	switch {
	case deadlineExceeded:
		result.kind = "timeout"
	case runCtxErr != nil:
		result.kind = "cancelled"
	case err == nil && !output.buildFailed:
		result.kind = "passed"
		result.signalKilled = false // Successful commands can only have logged a signal.
	case output.buildFailed:
		result.kind = "build-error"
	case output.timedOut:
		result.kind = "timeout"
	default:
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(output.failed) != 0 {
			result.kind = "failed"
		} else if errors.As(err, &exit) && !result.signalKilled && output.isCrashAfterTestStart() {
			result.kind = "failed"
			result.crashed = true
			result.crashReason = output.failedCrashReason()
			result.failed = output.inflightTests()
			result.culprits, result.leaked = output.crashCulprits()
		} else {
			result.kind = "error"
			result.preTestFailed = output.hasPreTestPackageFailure() || (len(output.startedTests) == 0)
		}
		if err != nil && result.detail == "" {
			result.detail = err.Error()
		}
	}
	if result.signalKilled && result.kind == "error" {
		reason := output.signalReason
		if reason == "" && err != nil {
			reason = err.Error()
		}
		if reason == "signal: killed" {
			result.rawSignalDetail = result.detail
			result.detail = "process killed by signal (possibly out of memory): " + reason
			if len(result.inflight) > 0 {
				result.detail += "; running: " + summarizeList(result.inflight, 5)
			}
		}
	}
	testStarted := output.direct || len(output.startedPkgs) > 0 || len(output.startedTests) > 0
	if testStarted && result.kind != "passed" && result.kind != "build-error" {
		switch {
		case deadlineExceeded || testTimedOut:
			result.abnormalExit = true
			result.abnormalReason = "timeout"
		case runCtxErr != nil:
			result.abnormalExit = true
			result.abnormalReason = "cancelled"
		case result.signalKilled:
			result.abnormalExit = true
			result.abnormalReason = "signal"
		case result.crashed || output.hasFailedPackageCrash():
			result.abnormalExit = true
			result.abnormalReason = "crash"
		case exitCode == 2:
			result.abnormalExit = true
			result.abnormalReason = "exit-2"
		}
	}
}

// initFrame matches a stack frame of a package initializer: a variable
// initializer (pkg.init), an init function (pkg.init.0) or a closure in either.
// A method named init has a receiver, which the package path cannot contain.
var initFrame = regexp.MustCompile(`^([^\s()]+)\.init(?:\.[0-9]+)?(?:\.func[0-9]+(?:\.[0-9]+)*)?\(.*\)$`)

// noteInitFrame records initializers on a panic's stack. Only a panic counts;
// other fatal errors and TestMain exits stay infrastructure failures.
func (o *commandOutput) noteInitFrame(pkg, line string) {
	reason := o.crashReason
	if !o.direct {
		reason = o.crashReasonByPkg[pkg]
	}
	if !strings.HasPrefix(reason, "panic: ") {
		return
	}
	match := initFrame.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
	if match == nil {
		return
	}
	// The linker escapes dots in the last path element, as in yaml%2ev3.
	path, err := url.PathUnescape(match[1])
	if err != nil {
		return
	}
	if o.initPanics == nil {
		o.initPanics = make(map[string][]string)
	}
	if !slices.Contains(o.initPanics[pkg], path) {
		o.initPanics[pkg] = append(o.initPanics[pkg], path)
	}
}

func (o *commandOutput) preTestInitPanics() []string {
	if o.direct {
		if len(o.startedTests) != 0 {
			return nil
		}
		return o.initPanics[""]
	}
	var paths []string
	for _, pkg := range slices.Sorted(maps.Keys(o.initPanics)) {
		if pkg != "" && o.packages[pkg] == "fail" && len(o.startedByPkg[pkg]) == 0 {
			paths = append(paths, o.initPanics[pkg]...)
		}
	}
	return paths
}

// attributeInitPanic turns a mutant run that panicked inside a package
// initializer of the target module into a failure. The same initializers
// completed in the baseline, so the panic is a kill and not the kind of
// infrastructure failure that ends a binary before its first test.
func (s *session) attributeInitPanic(res *commandResult) {
	if res.kind != "error" || !res.preTestFailed || res.signalKilled || !slices.ContainsFunc(res.initPanics, s.inTargetModule) {
		return
	}
	res.kind, res.crashed, res.preTestFailed = "failed", true, false
	for _, pkg := range slices.Sorted(maps.Keys(res.pkgPanicLines)) {
		if lines := res.pkgPanicLines[pkg]; res.crashReason == "" && len(lines) != 0 {
			res.crashReason = lines[0]
		}
	}
	res.abnormalExit, res.abnormalReason = true, "crash"
}

func (s *session) inTargetModule(path string) bool {
	path = strings.TrimSuffix(path, "_test")
	return slices.ContainsFunc(s.packages, func(pkg target.Package) bool {
		return path == pkg.Path || pkg.Module != "" && (path == pkg.Module || strings.HasPrefix(path, pkg.Module+"/"))
	})
}

func (o *commandOutput) isCrashAfterTestStart() bool {
	if o.direct {
		return len(o.startedTests) != 0 && o.crashed
	}
	if o.hasPreTestPackageFailure() {
		return false
	}
	hasFailedPkg := false
	for pkg, state := range o.packages {
		if state != "fail" {
			continue
		}
		hasFailedPkg = true
		if len(o.startedByPkg[pkg]) == 0 {
			return false
		}
		if o.crashedByPkg[pkg] || len(o.inflightForPkg(pkg)) > 0 {
			return true
		}
	}
	if !hasFailedPkg {
		return len(o.startedTests) != 0 && o.crashed
	}
	return false
}

func (o *commandOutput) hasPreTestPackageFailure() bool {
	for pkg, state := range o.packages {
		if state == "fail" && len(o.startedByPkg[pkg]) == 0 {
			return true
		}
	}
	return false
}

var externalSignalLines = []string{
	"signal: killed",
	"signal: terminated",
	"signal: interrupt",
	"signal: hangup",
	"signal: quit",
	"signal: user defined signal 1",
	"signal: user defined signal 2",
	"signal: broken pipe",
	"signal: alarm clock",
	"signal: CPU time limit exceeded",
	"signal: file size limit exceeded",
}

// testingLogLine matches the header line testing writes for t.Log, t.Error
// and friends: indentation, a Go source file name, a line number and ": ".
var testingLogLine = regexp.MustCompile(`^[ \t]+[^ \t:]+\.go:[0-9]+: `)

func isExternalSignalLine(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", false
	}
	if strings.HasPrefix(trimmed, "SIGQUIT:") {
		return trimmed, true
	}
	// The go command prints "signal: killed" on its own line, but when the
	// killed test binary's last output had no trailing newline the two are
	// concatenated ("progresssignal: killed"), so a suffix match is needed.
	// A line in testing's t.Log/t.Error format ("    file_test.go:12: msg")
	// is the test's own complete log message, so it never carries the go
	// command's report and is excluded from the suffix match.
	testLog := testingLogLine.MatchString(line)
	for _, sig := range externalSignalLines {
		if trimmed == sig || (!testLog && strings.HasSuffix(trimmed, sig)) {
			return sig, true
		}
	}
	return "", false
}

// A test may print even a bare "signal: killed" before a real panic.
// Only the end of its event stream distinguishes that log from the go
// command's report after an unfinished test.
func testLogSignal(line string) string {
	trimmed := strings.TrimSpace(line)
	for _, sig := range externalSignalLines {
		if strings.HasSuffix(trimmed, sig) {
			return sig
		}
	}
	return ""
}

func isCrashLine(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, limitPanicPrefix) {
		return "", false
	}
	// A newline at the start of a panic value leaves only the runtime separator.
	if trimmed == "panic:" && strings.HasPrefix(strings.TrimLeft(strings.TrimRight(line, "\r\n"), " \t"), "panic: ") {
		return "panic: ", true
	}
	switch trimmed {
	case "signal: segmentation fault",
		"signal: aborted",
		"signal: bus error",
		"signal: floating point exception",
		"signal: illegal instruction",
		"signal: trace/breakpoint trap":
		return trimmed, true
	}
	for _, prefix := range []string{"panic: ", "fatal error: ", "SIGSEGV:", "SIGABRT:", "SIGBUS:", "SIGFPE:"} {
		if strings.HasPrefix(trimmed, prefix) {
			return trimmed, true
		}
	}
	return "", false
}

type commandOutput struct {
	tail             bytes.Buffer
	line             []byte
	discardLine      bool
	failed           []string
	tests            []string
	events           []string
	direct           bool
	inventory        map[string][]string
	packages         map[string]string
	startedPkgs      map[string]bool
	pkgStartTime     map[string]time.Time
	timedOutPkgs     map[string]bool
	buildFailed      bool
	timedOut         bool
	crashed          bool
	signalKilled     bool
	signalReason     string
	crashReason      string
	crashedByPkg     map[string]bool
	crashReasonByPkg map[string]string
	initPanics       map[string][]string
	pkgPanicLines    map[string][]string
	pkgFailedTests   map[string][]string
	pkgFailureLines  map[string][]string
	binaryTest       string
	testOutputLines  map[string][]string
	testStackFrames  map[string]*stackFrames
	startedTests     []string
	startedByPkg     map[string][]string
	finishedTests    map[string]bool
	finishedByPkg    map[string]map[string]bool
	diagnostics      []compilerDiagnostic
	moreDiagnostics  bool
	failedBuilds     map[string]bool
	// crashStacks holds the test named by the goroutine that crashed, to find
	// crashCulprits.
	crashStacks    map[string]*crashStack
	pkgElapsed     map[string]time.Duration
	maxTestElapsed time.Duration
	hasTestElapsed bool
	// testClocks holds the tests that have not ended.
	testClocks  map[testID]*testClock
	testElapsed map[string]map[string]time.Duration
	watch       *hangWatch
	limitPanics map[string]limitPanic
	began       time.Time // when the command started
	// workDir is what go test -work printed, and workLine the line it is in.
	workDir, workLine string
	// pendingSignals holds tests whose last output ended with a possible
	// signal report. A later test event of the same package,
	// or the package passing, means it was a real log line; otherwise it was
	// output cut off by an external kill, resolved when the package fails or
	// the output ends.
	pendingSignals map[string]string
	runFinished    map[string]bool // Packages that printed the final m.Run result.
}

// resolvePendingSignalsFor treats unresolved candidates (for pkg, or all when
// pkg is "*") as external signal reports.
func (o *commandOutput) resolvePendingSignalsFor(pkg string) {
	for _, key := range slices.Sorted(maps.Keys(o.pendingSignals)) {
		keyPkg, _, _ := strings.Cut(key, "\x00")
		if pkg == "*" || keyPkg == pkg {
			o.signalKilled = true
			if o.signalReason == "" {
				o.signalReason = o.pendingSignals[key]
			}
			delete(o.pendingSignals, key)
		}
	}
}

func (o *commandOutput) dropPendingSignalsFor(pkg string) {
	for key := range o.pendingSignals {
		if keyPkg, _, _ := strings.Cut(key, "\x00"); keyPkg == pkg {
			delete(o.pendingSignals, key)
		}
	}
}

// resolvePendingSignals is called once the command's output has ended.
func (o *commandOutput) resolvePendingSignals() {
	o.resolvePendingSignalsFor("*")
}

func (o *commandOutput) allInflightByPkg() map[string][]string {
	if len(o.startedByPkg) == 0 {
		return nil
	}
	out := make(map[string][]string)
	for pkg := range o.startedByPkg {
		if inflight := o.inflightForPkg(pkg); len(inflight) > 0 {
			out[pkg] = inflight
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (o *commandOutput) observedElapsed(endTime time.Time) map[string]time.Duration {
	if len(o.pkgStartTime) == 0 {
		return nil
	}
	out := make(map[string]time.Duration, len(o.pkgStartTime))
	for pkg, start := range o.pkgStartTime {
		d := endTime.Sub(start)
		if d < 0 {
			d = 0
		}
		out[pkg] = d
	}
	return out
}

func (o *commandOutput) notePanicLine(pkg, line string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	if o.pkgPanicLines == nil {
		o.pkgPanicLines = make(map[string][]string)
	}
	lines := o.pkgPanicLines[pkg]
	if len(lines) >= 5 || slices.Contains(lines, trimmed) {
		return
	}
	o.pkgPanicLines[pkg] = append(lines, trimmed)
}

func (o *commandOutput) inflightForPkg(pkg string) []string {
	var tests []string
	fin := o.finishedByPkg[pkg]
	for _, name := range o.startedByPkg[pkg] {
		if !fin[name] && !slices.Contains(tests, name) {
			tests = append(tests, name)
		}
	}
	return tests
}

func (o *commandOutput) inflightTests() []string {
	if !o.direct && len(o.startedByPkg) > 0 {
		var tests []string
		for pkg, state := range o.packages {
			if state != "fail" {
				continue
			}
			for _, name := range o.inflightForPkg(pkg) {
				if !slices.Contains(tests, name) {
					tests = append(tests, name)
				}
			}
		}
		if len(tests) > 0 {
			return tests
		}
	}
	var tests []string
	for _, name := range o.startedTests {
		if !o.finishedTests[name] && !slices.Contains(tests, name) {
			tests = append(tests, name)
		}
	}
	return tests
}

func (o *commandOutput) markFinished(pkg, test string) {
	if o.finishedTests == nil {
		o.finishedTests = make(map[string]bool)
	}
	o.finishedTests[test] = true
	if pkg != "" {
		if o.finishedByPkg == nil {
			o.finishedByPkg = make(map[string]map[string]bool)
		}
		if o.finishedByPkg[pkg] == nil {
			o.finishedByPkg[pkg] = make(map[string]bool)
		}
		o.finishedByPkg[pkg][test] = true
	}
}

func (o *commandOutput) noteCrash(pkg, text string) {
	if reason, external := isExternalSignalLine(text); external {
		// TestMain may log the exit of a child during cleanup after m.Run.
		if o.runFinished[pkg] {
			return
		}
		if !o.direct || strings.HasPrefix(reason, "SIGQUIT:") {
			o.signalKilled = true
			if o.signalReason == "" {
				o.signalReason = reason
			}
			return
		}
	}
	if reason, ok := isCrashLine(text); ok {
		if !o.crashed {
			o.crashed = true
			o.crashReason = reason
		}
		o.notePanicLine(pkg, reason)
		if pkg != "" {
			if o.crashedByPkg == nil {
				o.crashedByPkg = make(map[string]bool)
			}
			o.crashedByPkg[pkg] = true
			if o.crashReasonByPkg == nil {
				o.crashReasonByPkg = make(map[string]string)
			}
			if _, exists := o.crashReasonByPkg[pkg]; !exists {
				o.crashReasonByPkg[pkg] = reason
			}
		}
	}
}

func (o *commandOutput) hasFailedPackageCrash() bool {
	if o.direct {
		return o.crashed
	}
	if o.crashedByPkg[""] {
		return true
	}
	for pkg, crashed := range o.crashedByPkg {
		if !crashed || pkg == "" {
			continue
		}
		state := o.packages[pkg]
		if state == "fail" || state == "" {
			return true
		}
	}
	return false
}

func (o *commandOutput) failedCrashReason() string {
	for pkg, state := range o.packages {
		if state == "fail" {
			if reason := o.crashReasonByPkg[pkg]; reason != "" {
				return reason
			}
		}
	}
	return o.crashReason
}

func (o *commandOutput) Write(data []byte) (int, error) {
	const limit = 64 * 1024
	if len(data) >= limit {
		o.tail.Reset()
		o.tail.Write(data[len(data)-limit:])
	} else {
		if excess := o.tail.Len() + len(data) - limit; excess > 0 {
			o.tail.Next(excess)
		}
		o.tail.Write(data)
	}
	for pending := data; len(pending) != 0; {
		idx := bytes.IndexByte(pending, '\n')
		if idx < 0 {
			o.add(pending)
			break
		}
		o.add(pending[:idx])
		o.finish()
		pending = pending[idx+1:]
	}
	return len(data), nil
}

func (o *commandOutput) add(data []byte) {
	const lineLimit = 64 * 1024
	if !o.discardLine && len(o.line)+len(data) <= lineLimit {
		o.line = append(o.line, data...)
	} else {
		o.discardLine = true
		o.line = o.line[:0]
		o.moreDiagnostics = true
	}
}

func (o *commandOutput) finish() {
	line := string(o.line)
	o.line = o.line[:0]
	o.discardLine = false
	if line == "" {
		return
	}
	if o.direct {
		o.recordBinary(line)
		return
	}
	if line[0] != '{' {
		o.noteWorkDir(line, line)
		o.noteCrash("", line)
		return
	}
	var event struct {
		Time                                                   string
		Action, Test, Package, ImportPath, FailedBuild, Output string
		Elapsed                                                *float64
	}
	if json.Unmarshal([]byte(line), &event) != nil {
		return
	}
	if event.Action == "build-output" {
		o.noteWorkDir(event.Output, line)
		for _, diagnostic := range parseCompilerOutput(event.ImportPath, event.Output) {
			if slices.Contains(o.diagnostics, diagnostic) {
				continue
			}
			if len(o.diagnostics) == 128 {
				o.moreDiagnostics = true
				break
			}
			o.diagnostics = append(o.diagnostics, diagnostic)
		}
	}
	if event.FailedBuild != "" || event.Action == "build-fail" {
		o.buildFailed = true
		key := event.FailedBuild
		if key == "" {
			key = event.ImportPath
		}
		if o.failedBuilds == nil {
			o.failedBuilds = make(map[string]bool)
		}
		o.failedBuilds[key] = true
	}
	if event.Package != "" {
		if o.startedPkgs == nil {
			o.startedPkgs = make(map[string]bool)
		}
		o.startedPkgs[event.Package] = true
		if o.pkgStartTime == nil {
			o.pkgStartTime = make(map[string]time.Time)
		}
		if _, exists := o.pkgStartTime[event.Package]; !exists {
			if ts, err := time.Parse(time.RFC3339Nano, event.Time); err == nil {
				o.pkgStartTime[event.Package] = ts
			} else {
				o.pkgStartTime[event.Package] = time.Now()
			}
		}
	}
	if event.Test == "" && event.Action == "output" {
		switch strings.TrimRight(event.Output, "\r\n") {
		case "PASS", "FAIL":
			if o.runFinished == nil {
				o.runFinished = make(map[string]bool)
			}
			o.runFinished[event.Package] = true
			o.dropPendingSignalsFor(event.Package)
		}
	}
	if event.Test != "" && len(o.pendingSignals) != 0 {
		// go test prints its signal report only after the test binary has
		// died, so any later event from any test of the package proves the
		// earlier line was ordinary log output.
		o.dropPendingSignalsFor(event.Package)
	}
	if event.Test == "" && (event.Action == "pass" || event.Action == "skip" || event.Action == "fail") {
		if event.Action == "fail" {
			o.resolvePendingSignalsFor(event.Package)
		} else {
			// A package that passed or was skipped was not killed.
			o.dropPendingSignalsFor(event.Package)
		}
		if o.packages == nil {
			o.packages = make(map[string]string)
		}
		o.packages[event.Package] = event.Action
		if event.Elapsed != nil && *event.Elapsed >= 0 {
			d := time.Duration(*event.Elapsed * float64(time.Second))
			if o.pkgElapsed == nil {
				o.pkgElapsed = make(map[string]time.Duration)
			}
			if event.Package != "" {
				o.pkgElapsed[event.Package] = d
			}
			if event.Action == "pass" {
				o.hasTestElapsed = true
				if d > o.maxTestElapsed {
					o.maxTestElapsed = d
				}
			}
		}
	}
	if event.Test != "" {
		at, err := time.Parse(time.RFC3339Nano, event.Time)
		if err != nil {
			at = time.Now()
		}
		o.noteTestAction(event.Package, event.Test, event.Action, at, event.Elapsed)
		switch event.Action {
		case "output":
			o.noteReport(testID{event.Package, event.Test}, strings.TrimSpace(event.Output))
			o.noteTestOutput(event.Package, event.Test, event.Output)
		case "run", "pass", "skip", "fail":
			if o.inventory == nil {
				o.inventory = make(map[string][]string)
			}
			o.inventory[event.Package] = append(o.inventory[event.Package], event.Action+":"+event.Test)
			if event.Action == "run" {
				o.startedTests = append(o.startedTests, event.Test)
				if event.Package != "" {
					if o.startedByPkg == nil {
						o.startedByPkg = make(map[string][]string)
					}
					o.startedByPkg[event.Package] = append(o.startedByPkg[event.Package], event.Test)
				}
			} else {
				o.markFinished(event.Package, event.Test)
			}
			if event.Action == "fail" {
				o.failed = append(o.failed, event.Test)
				if event.Package != "" {
					if o.pkgFailedTests == nil {
						o.pkgFailedTests = make(map[string][]string)
					}
					if !slices.Contains(o.pkgFailedTests[event.Package], event.Test) {
						o.pkgFailedTests[event.Package] = append(o.pkgFailedTests[event.Package], event.Test)
					}
					o.noteFailureLines(event.Package, event.Test)
				}
			}
			if event.Action == "pass" || event.Action == "skip" || event.Action == "fail" {
				delete(o.testOutputLines, event.Package+"\x00"+event.Test)
				delete(o.testStackFrames, event.Package+"\x00"+event.Test)
			}
		}
	}
	if strings.HasPrefix(event.Output, limitPanicPrefix) {
		o.noteTimeout(event.Package)
		if at, err := time.Parse(time.RFC3339Nano, event.Time); err == nil {
			o.noteLimitPanic(event.Package, event.Output, at.Sub(o.pkgStartTime[event.Package]))
		}
		o.notePanicLine(event.Package, event.Output)
	} else if event.Output != "" {
		var sig string
		if event.Test != "" {
			sig = testLogSignal(event.Output)
		}
		if sig != "" {
			if o.pendingSignals == nil {
				o.pendingSignals = make(map[string]string)
			}
			o.pendingSignals[event.Package+"\x00"+event.Test] = sig
		} else {
			o.noteCrash(event.Package, event.Output)
		}
		o.noteCrashStack(event.Package, event.Output)
		if event.Test == "" {
			o.noteInitFrame(event.Package, event.Output)
		}
	}
}

func (o *commandOutput) noteTimeout(pkg string) {
	o.timedOut = true
	if pkg != "" {
		if o.timedOutPkgs == nil {
			o.timedOutPkgs = make(map[string]bool)
		}
		o.timedOutPkgs[pkg] = true
	}
}

// noteStackLine reports whether output is part of a goroutine dump printed
// while test was running.
func (o *commandOutput) noteStackLine(pkg, test, output string) bool {
	key := pkg + "\x00" + test
	if o.testStackFrames[key] == nil {
		if !strings.HasPrefix(output, "goroutine ") {
			return false
		}
		if o.testStackFrames == nil {
			o.testStackFrames = make(map[string]*stackFrames)
		}
		o.testStackFrames[key] = &stackFrames{}
	}
	return o.testStackFrames[key].consume(pkg, output)
}

func (o *commandOutput) noteTestOutput(pkg, test, line string) {
	trimmed := strings.TrimSpace(line)
	if o.noteStackLine(pkg, test, line) {
		return // Frames must not push out the test's own messages.
	}
	if trimmed != "" && !strings.HasPrefix(trimmed, "=== ") && !strings.HasPrefix(trimmed, "--- ") && !strings.HasPrefix(trimmed, "PASS") && !strings.HasPrefix(trimmed, "FAIL") {
		key := pkg + "\x00" + test
		if o.testOutputLines == nil {
			o.testOutputLines = make(map[string][]string)
		}
		lines := o.testOutputLines[key]
		if len(lines) >= 3 {
			lines = append(lines[1:], trimmed)
		} else {
			lines = append(lines, trimmed)
		}
		o.testOutputLines[key] = lines
	}
}

func (o *commandOutput) noteFailureLines(pkg, test string) {
	key := pkg + "\x00" + test
	var frames []string
	if stack := o.testStackFrames[key]; stack != nil {
		frames = stack.user
	}
	for _, msg := range slices.Concat(frames, o.testOutputLines[key]) {
		if o.pkgFailureLines == nil {
			o.pkgFailureLines = make(map[string][]string)
		}
		if slices.Contains(o.pkgPanicLines[pkg], msg) {
			continue // The summary prints panics separately.
		}
		if len(o.pkgFailureLines[pkg]) < 5 && !slices.Contains(o.pkgFailureLines[pkg], msg) {
			o.pkgFailureLines[pkg] = append(o.pkgFailureLines[pkg], msg)
		}
	}
}

func (o *commandOutput) recordBinary(line string) {
	if strings.HasPrefix(line, limitPanicPrefix) {
		o.timedOut = true
		o.noteLimitPanic("", line, time.Since(o.began))
		o.notePanicLine("", line)
		return
	}
	o.noteCrash("", line)
	o.noteCrashStack("", line)
	o.noteInitFrame("", line)
	_, framed, ok := strings.Cut(line, "\x16")
	if !ok {
		if o.binaryTest != "" {
			o.noteTestOutput("", o.binaryTest, line)
		}
		return
	}
	framed = strings.TrimLeft(framed, " \t")
	if test, ok := strings.CutPrefix(framed, "=== NAME "); ok {
		o.binaryTest = strings.TrimSpace(test)
		return
	}
	if test, ok := strings.CutPrefix(framed, "=== RUN   "); ok {
		test = strings.TrimSpace(test)
		o.binaryTest = test
		o.tests = append(o.tests, test)
		o.startedTests = append(o.startedTests, test)
		o.events = append(o.events, "run:"+test)
		o.noteTestAction("", test, "run", time.Now(), nil)
		return
	}
	for _, action := range []string{"pause", "cont"} {
		if test, ok := strings.CutPrefix(framed, "=== "+strings.ToUpper(action)+" "); ok {
			o.binaryTest = strings.TrimSpace(test)
			o.noteTestAction("", o.binaryTest, action, time.Now(), nil)
			return
		}
	}
	for _, status := range []string{"PASS", "SKIP", "FAIL"} {
		test, ok := strings.CutPrefix(framed, "--- "+status+": ")
		if !ok {
			continue
		}
		if i := strings.Index(test, " ("); i >= 0 {
			test = test[:i]
		}
		test = strings.TrimSpace(test)
		o.markFinished("", test)
		o.noteTestAction("", test, strings.ToLower(status), time.Now(), nil)
		o.events = append(o.events, strings.ToLower(status)+":"+test)
		if status == "FAIL" {
			o.failed = append(o.failed, test)
			o.noteFailureLines("", test)
		}
		delete(o.testOutputLines, "\x00"+test)
		delete(o.testStackFrames, "\x00"+test)
		o.binaryTest = ""
		return
	}
}

var _ io.Writer = (*commandOutput)(nil)

// appendGODEBUG appends setting to GODEBUG (later settings take precedence),
// creating the variable when absent.
func appendGODEBUG(env []string, setting string, caseInsensitive bool) []string {
	target := envKeyLookup("GODEBUG", caseInsensitive)
	out := make([]string, 0, len(env)+1)
	current := ""
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if envKeyLookup(key, caseInsensitive) == target {
			current = value
			continue
		}
		out = append(out, entry)
	}
	if current != "" {
		setting = current + "," + setting
	}
	return append(out, "GODEBUG="+setting)
}

// errForcedShutdown is returned when a command would start after a forced
// shutdown (second shutdown signal) has begun.
var errForcedShutdown = errors.New("forced shutdown in progress: not starting new processes")

// processRegistry tracks started commands that have not been reaped yet, so a
// forced shutdown can kill them before the CLI exits. Starting a process and
// registering it happen under the same lock as the sweep, so the sweep cannot
// miss a process group that is being created, and nothing starts afterwards.
// An entry is removed under outcome.mu before cmd.Wait reaps the leader, so
// the process group / job a kill function targets cannot have been recycled.
type processRegistry struct {
	rw     sync.RWMutex
	mapMu  sync.Mutex
	forced bool
	kill   map[*killGraceOutcome]func()
}

// start runs startFn (which starts the process and returns its kill
// function) atomically with respect to killAll.
func (r *processRegistry) start(outcome *killGraceOutcome, startFn func() (func(), error)) error {
	r.rw.RLock()
	defer r.rw.RUnlock()
	if r.forced {
		return errForcedShutdown
	}
	kill, err := startFn()
	if err != nil {
		return err
	}
	if kill != nil {
		r.mapMu.Lock()
		defer r.mapMu.Unlock()
		if r.kill == nil {
			r.kill = make(map[*killGraceOutcome]func())
		}
		r.kill[outcome] = kill
	}
	return nil
}

func (r *processRegistry) remove(outcome *killGraceOutcome) {
	r.mapMu.Lock()
	defer r.mapMu.Unlock()
	delete(r.kill, outcome)
}

func (r *processRegistry) killAll() {
	r.rw.Lock()
	defer r.rw.Unlock()
	r.mapMu.Lock()
	defer r.mapMu.Unlock()
	r.forced = true
	for _, kill := range r.kill {
		kill()
	}
}

var activeProcesses processRegistry

// KillActiveProcesses immediately kills every running test, build and hook
// process group (Unix) or job (Windows) started by this package, skipping any
// remaining kill grace, and refuses to start new ones. It is meant for a
// forced exit after a second shutdown signal; the caller should exit right
// afterwards.
func KillActiveProcesses() {
	activeProcesses.killAll()
}

// boundedStderr keeps at most limit bytes from the start and limit bytes from
// the end of what is written, mirroring how exec.Cmd.Output captures stderr
// for ExitError, so verbose helper commands cannot grow memory without bound.
type boundedStderr struct {
	limit   int
	prefix  []byte
	suffix  []byte
	skipped int64
}

func (w *boundedStderr) Write(p []byte) (int, error) {
	n := len(p)
	if room := w.limit - len(w.prefix); room > 0 {
		take := min(room, len(p))
		w.prefix = append(w.prefix, p[:take]...)
		p = p[take:]
	}
	if len(p) == 0 {
		return n, nil
	}
	w.suffix = append(w.suffix, p...)
	if extra := len(w.suffix) - w.limit; extra > 0 {
		w.skipped += int64(extra)
		w.suffix = append(w.suffix[:0], w.suffix[extra:]...)
	}
	return n, nil
}

func (w *boundedStderr) Bytes() []byte {
	if w.skipped == 0 {
		return append(append([]byte{}, w.prefix...), w.suffix...)
	}
	out := append([]byte{}, w.prefix...)
	out = fmt.Appendf(out, "\n... omitting %d bytes ...\n", w.skipped)
	return append(out, w.suffix...)
}
