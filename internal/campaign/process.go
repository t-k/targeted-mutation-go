package campaign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

type goEnvironment struct {
	GOROOT, GOOS, GOARCH, GOFLAGS    string
	GOVERSION, GOWORK, GOMOD         string
	GOCACHE, GOTMPDIR, GOMODCACHE    string
}

type killGraceOutcome struct {
	cancelRan   bool
	graceExited bool
	forcedKill  bool
}

type commandResult struct {
	kind             string
	detail           string
	failed           []string
	tests            []string
	events           []string
	inventory        map[string][]string
	packages         map[string]string
	pkgElapsed       map[string]time.Duration
	diagnostics      []compilerDiagnostic
	moreDiagnostics  bool
	failedBuilds     map[string]bool
	elapsed          time.Duration
	maxTestElapsed   time.Duration
	hasTestElapsed   bool
	deadlineExceeded bool
	testTimedOut     bool
	crashed          bool
	crashReason      string
	preTestFailed    bool
	graceExited      bool
	forcedKill       bool
}

func environment(ctx context.Context, dir string) (goEnvironment, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "-json", "GOROOT", "GOOS", "GOARCH", "GOFLAGS", "GOVERSION", "GOWORK", "GOMOD", "GOCACHE", "GOTMPDIR", "GOMODCACHE")
	cmd.Dir = dir
	configureProcess(cmd)
	out, err := cmd.Output()
	cleanupProcess(cmd)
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

func cleanEnv(overrides ...string) []string {
	env := os.Environ()
	remove := map[string]bool{"TMT_GO_TRACE": true, "TMT_GO_MUTATION": true, sourceWitnessEnvironment: true}
	for _, value := range overrides {
		key, _, _ := strings.Cut(value, "=")
		remove[key] = true
	}
	values := make([]string, 0, len(env)+len(overrides))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !remove[key] {
			values = append(values, entry)
		}
	}
	return append(values, overrides...)
}

func (s *session) workerEnv(overrides ...string) []string {
	if s.workerProcs > 0 {
		overrides = append([]string{"GOMAXPROCS=" + strconv.Itoa(s.workerProcs)}, overrides...)
	}
	return cleanEnv(overrides...)
}

func binaryEnv(env goEnvironment, trace, mutation string) []string {
	return cleanEnv("PATH="+filepath.Join(env.GOROOT, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMT_GO_TRACE="+trace, "TMT_GO_MUTATION="+mutation)
}

func runCommand(ctx context.Context, limit time.Duration, dir string, env []string, path string, args ...string) commandResult {
	return runCommandGrace(ctx, limit, defaultKillGrace, dir, env, path, args...)
}

func runCommandGrace(ctx context.Context, limit, grace time.Duration, dir string, env []string, path string, args ...string) commandResult {
	return runCommandIsolated(ctx, limit, grace, false, dir, env, path, args...)
}

func runCommandIsolated(ctx context.Context, limit, grace time.Duration, isolateNetwork bool, dir string, env []string, path string, args ...string) commandResult {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	direct := filepath.IsAbs(path)
	execPath, execArgs := path, args
	if isolateNetwork {
		execPath, execArgs = wrapNetworkNone(path, args)
	}
	cmd := exec.CommandContext(ctx, execPath, execArgs...)
	cmd.Dir = dir
	cmd.Env = append(env, "PWD="+dir)
	output := commandOutput{direct: direct}
	cmd.Stdout, cmd.Stderr = &output, &output
	var outcome killGraceOutcome
	configureProcessGraceWithOutcome(cmd, grace, &outcome)
	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)
	runCtxErr := ctx.Err()
	if outcome.cancelRan {
		// cmd.Cancel already sent SIGTERM and waited up to grace; reap any stragglers.
		cleanupProcessGrace(cmd, 0)
	} else {
		cleanupProcessGraceWithOutcome(cmd, grace, &outcome)
	}
	if errors.Is(err, exec.ErrWaitDelay) && runCtxErr == nil && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	output.finish()
	deadlineExceeded := runCtxErr == context.DeadlineExceeded
	testTimedOut := output.timedOut && !output.buildFailed
	result := commandResult{detail: strings.TrimSpace(output.tail.String()), failed: output.failed, tests: output.tests, events: output.events, inventory: output.inventory, packages: output.packages,
		pkgElapsed: output.pkgElapsed, diagnostics: output.diagnostics, moreDiagnostics: output.moreDiagnostics, failedBuilds: output.failedBuilds, elapsed: elapsed, maxTestElapsed: output.maxTestElapsed, hasTestElapsed: output.hasTestElapsed, deadlineExceeded: deadlineExceeded, testTimedOut: testTimedOut,
		graceExited: outcome.graceExited, forcedKill: outcome.forcedKill}
	switch {
	case deadlineExceeded:
		result.kind = "timeout"
	case runCtxErr != nil:
		result.kind = "cancelled"
	case err == nil && !output.buildFailed:
		result.kind = "passed"
	case output.buildFailed:
		result.kind = "build-error"
	case output.timedOut:
		result.kind = "timeout"
	default:
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(output.failed) != 0 {
			result.kind = "failed"
		} else if errors.As(err, &exit) && output.isCrashAfterTestStart() {
			result.kind = "failed"
			result.crashed = true
			result.crashReason = output.failedCrashReason()
			result.failed = output.inflightTests()
		} else {
			result.kind = "error"
			result.preTestFailed = output.hasPreTestPackageFailure() || (len(output.startedTests) == 0)
		}
		if err != nil && result.detail == "" {
			result.detail = err.Error()
		}
	}
	return result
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

func isCrashLine(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "panic: test timed out after ") {
		return "", false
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
	buildFailed      bool
	timedOut         bool
	crashed          bool
	crashReason      string
	crashedByPkg     map[string]bool
	crashReasonByPkg map[string]string
	startedTests     []string
	startedByPkg     map[string][]string
	finishedTests    map[string]bool
	finishedByPkg    map[string]map[string]bool
	diagnostics      []compilerDiagnostic
	moreDiagnostics  bool
	failedBuilds     map[string]bool
	pkgElapsed       map[string]time.Duration
	maxTestElapsed   time.Duration
	hasTestElapsed   bool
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
	if reason, ok := isCrashLine(text); ok {
		if !o.crashed {
			o.crashed = true
			o.crashReason = reason
		}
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
		o.noteCrash("", line)
		return
	}
	var event struct {
		Action, Test, Package, ImportPath, FailedBuild, Output string
		Elapsed                                                *float64
	}
	if json.Unmarshal([]byte(line), &event) != nil {
		return
	}
	if event.Action == "build-output" {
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
	if event.Test == "" && (event.Action == "pass" || event.Action == "skip" || event.Action == "fail") {
		if o.packages == nil {
			o.packages = make(map[string]string)
		}
		o.packages[event.Package] = event.Action
		if event.Action == "pass" && event.Elapsed != nil && *event.Elapsed >= 0 {
			o.hasTestElapsed = true
			d := time.Duration(*event.Elapsed * float64(time.Second))
			if o.pkgElapsed == nil {
				o.pkgElapsed = make(map[string]time.Duration)
			}
			if event.Package != "" {
				o.pkgElapsed[event.Package] = d
			}
			if d > o.maxTestElapsed {
				o.maxTestElapsed = d
			}
		}
	}
	if event.Test != "" {
		switch event.Action {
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
			}
		}
	}
	if strings.HasPrefix(event.Output, "panic: test timed out after ") {
		o.timedOut = true
	} else if event.Output != "" {
		o.noteCrash(event.Package, event.Output)
	}
}

func (o *commandOutput) recordBinary(line string) {
	if strings.HasPrefix(line, "panic: test timed out after ") {
		o.timedOut = true
		return
	}
	o.noteCrash("", line)
	_, framed, ok := strings.Cut(line, "\x16")
	if !ok {
		return
	}
	framed = strings.TrimLeft(framed, " \t")
	if test, ok := strings.CutPrefix(framed, "=== RUN   "); ok {
		test = strings.TrimSpace(test)
		o.tests = append(o.tests, test)
		o.startedTests = append(o.startedTests, test)
		o.events = append(o.events, "run:"+test)
		return
	}
	for _, status := range []string{"PASS", "SKIP", "FAIL"} {
		test, ok := strings.CutPrefix(framed, "--- "+status+": ")
		if !ok {
			continue
		}
		test, _, _ = strings.Cut(test, " ")
		o.markFinished("", test)
		o.events = append(o.events, strings.ToLower(status)+":"+test)
		if status == "FAIL" {
			o.failed = append(o.failed, test)
		}
		return
	}
}

var _ io.Writer = (*commandOutput)(nil)
