package campaign

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// A campaign needs the tests to pass twice without a mutant: as an ordinary go
// test, and then in the instrumented binary. No candidate may run before both have
// passed. A replay next to the ordinary baseline, or before it, can make a failing
// baseline pass, for example by leaving a file that the tests need, and it can
// collide with it. The compiler runs no test, so building the instrumented binary is
// the one step that can share the time of the ordinary baseline.

// earlyBuild is the instrumented build of the only test package, started together
// with the ordinary baseline.
type earlyBuild struct {
	overlay, binary string
	cancel          context.CancelFunc
	done            chan struct{}
	err             error // valid once done is closed
}

// canBuildEarly reports whether the instrumented build may run next to the ordinary
// baseline. That takes a second worker, which one test package leaves idle. The load
// of the compiler can slow the tests down, so an adaptive timeout, which derives from
// their duration, needs them to run alone. The comparison with previous tests can
// still drop probe sites after the ordinary baseline.
func (s *session) canBuildEarly(explicitTimeout bool) bool {
	return explicitTimeout && s.cfg.Jobs > 1 && s.cfg.Checkpoint == "" && len(s.sites) != 0 && len(s.testPackages) == 1 && !s.weakenedActive && len(s.virtualDirs) == 0
}

func (s *session) startEarlyBuild(ctx context.Context) *earlyBuild {
	ctx, cancel := context.WithCancel(ctx)
	e := &earlyBuild{binary: s.instrumentedBinary(0), cancel: cancel, done: make(chan struct{})}
	pkg := s.testPackages[0]
	bin := consumer{pkg: pkg.Path, dir: s.testDirectory(pkg), binary: e.binary}
	builder := *s
	go func() {
		defer close(e.done)
		if e.overlay, e.err = makeOverlay(builder.scratch, builder.replacements); e.err == nil {
			e.err = builder.buildTest(ctx, e.overlay, &bin, 1, true)
		}
	}()
	return e
}

// stop ends the build and waits for it. It does nothing if the build is over.
func (e *earlyBuild) stop() {
	e.cancel()
	<-e.done
}

// baselineBeside runs the ordinary baseline next to the build, which takes one of
// the jobs. The compiler can only disturb it by its load, which can also make the
// build of the tests fail, for example for lack of memory. If the baseline does not
// pass, it therefore runs again after the build has stopped, and that run decides.
func (e *earlyBuild) baselineBeside(ctx context.Context, jobs int, ordinary func(jobs int) commandResult, warn io.Writer) commandResult {
	base := ordinary(jobs - 1)
	if base.kind == "passed" || (base.kind != "timeout" && base.kind != "build-error") || ctx.Err() != nil {
		return base
	}
	e.stop()
	again := ordinary(jobs)
	if again.kind == "passed" && warn != nil {
		fmt.Fprintf(warn, "warning: the ordinary baseline did not pass next to the instrumented build (%s after %s), but passed alone; it is flaky or depends on the load of the machine\n",
			base.kind, base.elapsed.Round(time.Millisecond))
	}
	return again
}

// ready waits for the build and reports whether it succeeded.
func (e *earlyBuild) ready() bool {
	<-e.done
	return e.err == nil
}

// instrumentedBinary is the path of the instrumented test binary of testPackages[i].
func (s *session) instrumentedBinary(i int) string {
	return filepath.Join(s.scratch, fmt.Sprintf("package-%d.test%s", i, exeSuffix()))
}

// instrumentedOverlay writes the instrumented sources, unless the early build did.
func (s *session) instrumentedOverlay() (string, error) {
	if s.early != nil && s.early.ready() {
		return s.early.overlay, nil
	}
	return makeOverlay(s.scratch, s.replacements)
}

// observeBaseline builds bin and runs it without a mutant. The tests of the ordinary
// baseline may have changed a file of the package, such as an embedded one, while the
// early build read it. If the binary of that build does not repeat the baseline, it is
// therefore built once more, now that no test runs, and the new binary decides. A
// binary that repeats the baseline despite such a change goes unnoticed.
func (s *session) observeBaseline(ctx context.Context, bin *consumer, observe func() prepareOutcome) prepareOutcome {
	first := observe()
	if first.err == nil || ctx.Err() != nil || !s.builtEarly(bin) {
		return first
	}
	s.early = nil // run stops it
	if err := os.Remove(bin.binary); err != nil && !os.IsNotExist(err) {
		return first
	}
	again := observe()
	if again.err == nil && s.cfg.Warn != nil {
		fmt.Fprintf(s.cfg.Warn, "warning: the instrumented baseline did not pass with the binary built next to the ordinary baseline (%s), but passed with a new one; the tests change files of the package or are flaky. Pass --jobs 1 to build only while no test runs\n", first.kind)
	}
	return again
}

// builtEarly reports whether bin is the result of the early build.
func (s *session) builtEarly(bin *consumer) bool {
	return s.early != nil && s.early.ready() && s.early.binary == bin.binary
}

// buildInstrumented builds bin with probes, unless already built. An early
// build that failed or was stopped is repeated here, where its failure is reported.
func (s *session) buildInstrumented(ctx context.Context, bin *consumer) error {
	if bin.builtTogether || s.builtEarly(bin) {
		return nil
	}
	jobs := 1
	if s.cfg.Jobs > 1 {
		consumers := max(1, len(s.consumers))
		jobs = max(1, min(s.cfg.Jobs, runtime.GOMAXPROCS(0))/min(s.cfg.Jobs, consumers))
	}
	return s.buildTest(ctx, s.overlay, bin, jobs, true)
}

// goTestBinaryName follows cmd/go's module-aware DefaultExecName.
// An empty result leaves ambiguous paths to the individual builds.
func goTestBinaryName(pkgPath string) string {
	dir, name := path.Split(pkgPath)
	if v, ok := strings.CutPrefix(name, "v"); ok && v != "" && v != "1" && v[0] != '0' && strings.Trim(v, "0123456789") == "" {
		_, name = path.Split(strings.TrimSuffix(dir, "/"))
	}
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name + ".test" + exeSuffix()
}

// buildTogether shares compilation of instrumented dependencies. Like buildTest,
// it resolves every import path from cfg.Dir. Consumer directories are only
// working directories for running the resulting tests.
func (s *session) buildTogether(ctx context.Context) {
	if len(s.consumers) < 2 || len(s.virtualDirs) != 0 || s.early != nil {
		return
	}
	names := make(map[string]bool, len(s.consumers))
	for _, bin := range s.consumers {
		name := strings.ToLower(goTestBinaryName(bin.pkg))
		if name == "" || names[name] {
			return
		}
		names[name] = true
	}
	dir, err := os.MkdirTemp(s.scratch, "batch-")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	jobs := max(1, min(s.cfg.Jobs, runtime.GOMAXPROCS(0)))
	args := []string{"test", "-c", "-vet=off", "-o", dir + string(filepath.Separator), "-overlay=" + s.overlay, fmt.Sprintf("-p=%d", jobs)}
	args = append(args, s.buildFlags()...)
	for _, bin := range s.consumers {
		args = append(args, bin.pkg)
	}
	build := runCommandGrace(ctx, s.cfg.BuildTimeout, s.killGrace(), s.cfg.Dir, s.workerEnv(), "go", args...)
	if build.kind != "passed" {
		return
	}

	// Publish only a complete set. On failure the individual builds supply
	// the usual per-package diagnostics.
	paths := make([]string, len(s.consumers))
	for i, bin := range s.consumers {
		paths[i] = filepath.Join(dir, goTestBinaryName(bin.pkg))
		if info, err := os.Stat(paths[i]); err != nil || !info.Mode().IsRegular() {
			return
		}
	}
	for i, bin := range s.consumers {
		if err := os.Rename(paths[i], bin.binary); err != nil {
			for _, placed := range s.consumers[:i] {
				_ = os.Remove(placed.binary)
			}
			return
		}
	}
	for i := range s.consumers {
		s.consumers[i].builtTogether = true
	}
}
