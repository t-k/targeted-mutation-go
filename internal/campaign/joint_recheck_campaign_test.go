package campaign

import (
	"net"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// freeAddress returns a local TCP address that nobody listens on.
func freeAddress(t *testing.T) string {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer free.Close()
	return free.Addr().String()
}

func verdictsOf(report Report) []string {
	var all []string
	for _, f := range report.Findings {
		all = append(all, f.ID+" "+f.Status+" "+f.Detail)
	}
	slices.Sort(all)
	return all
}

// hangSource has several mutants in line 5 that hang.
const hangSource = `package hang

func Sum(n int) int {
	total := 0
	for i := 0; i != n; i++ {
		total += i
	}
	return total
}

func Down(n int) int {
	steps := 0
	for n > 0 {
		n--
		steps++
	}
	return steps
}
`

// Hanging mutants get the verdicts of --jobs 1 in both modes.
func TestTimeoutRecheckKeepsSerialVerdicts(t *testing.T) {
	skipSlowInShort(t)
	const checks = "\ttime.Sleep(500 * time.Millisecond)\n\tif Sum(4) != 6 || Down(3) != 3 {\n\t\tt.Fatal()\n\t}\n}\n"
	const lock = "\tlock, err := net.Listen(\"tcp\", \"ADDRESS\")\n\tfor ; err != nil; lock, err = net.Listen(\"tcp\", \"ADDRESS\") {\n\t\ttime.Sleep(10 * time.Millisecond)\n\t}\n\tdefer lock.Close()\n"
	for name, tc := range map[string]struct {
		mode, tests, hook string
	}{
		"serial":      {mode: TimeoutRecheckSerial, tests: checks},
		"independent": {mode: TimeoutRecheckJoint, tests: checks},
		// A hanging mutant keeps the port, so the control fails. The port is free
		// again as soon as its process is killed.
		"shared port":  {mode: TimeoutRecheckJoint, tests: lock + checks},
		"cleanup hook": {mode: TimeoutRecheckJoint, tests: checks, hook: "true"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/hang\n\ngo 1.26.0\n")
			fixture(t, dir, "hang.go", hangSource)
			fixture(t, dir, "hang_test.go", "package hang\n\nimport (\n\t\"net\"\n\t\"testing\"\n\t\"time\"\n)\n\nvar _ = net.Listen\n\nfunc TestLoops(t *testing.T) {\n"+strings.ReplaceAll(tc.tests, "ADDRESS", freeAddress(t)))
			var warn strings.Builder
			run := func(jobs int) Report {
				report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Jobs: jobs, Full: true, Lines: []string{"hang.go:5"}, Warn: &warn, TimeoutRecheck: tc.mode,
					Timeout: 5 * time.Second, BaselineTimeout: time.Minute, BaselineTimeoutExplicit: true, KilledFindings: true, AfterAbnormalExit: tc.hook})
				if err != nil {
					t.Fatalf("--jobs %d: %v", jobs, err)
				}
				return report
			}
			parallel := run(5)
			jointly := strings.Contains(warn.String(), "confirmed side by side")
			serial := run(1)
			if serial.TimedOut < 2 {
				t.Fatalf("the fixture has %d hanging mutant(s)", serial.TimedOut)
			}
			if got, want := verdictsOf(parallel), verdictsOf(serial); !slices.Equal(got, want) || parallel.TimedOut != serial.TimedOut || parallel.Incomplete != 0 {
				t.Errorf("verdicts differ\n--jobs 5: %d timed out, %q\n--jobs 1: %d timed out, %q", parallel.TimedOut, got, serial.TimedOut, want)
			}
			if jointly && name != "independent" {
				t.Errorf("timeouts were confirmed side by side:\n%s", &warn)
			}
			// A busy machine disturbs the control, so false is no failure.
			t.Logf("confirmed side by side: %t", jointly)
		})
	}
}

// Three mutants take a lock that the tests without a mutant never touch. Each ends
// within the limit alone. In the parallel phase two of them wait too long for the first
// one, and next to each other the second of those exceeds even the longer limit of a
// joint run, while the control stays steady.
func TestMutantsThatWaitForEachOther(t *testing.T) {
	skipSlowInShort(t)
	for _, mode := range []string{TimeoutRecheckSerial, TimeoutRecheckJoint} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := orderFixture(t, strings.ReplaceAll(`func TestLock(t *testing.T) {
	time.Sleep(300 * time.Millisecond)
	if big, small, top := Big(5), Small(3), Top(7); !big && !small && !top {
		return
	}
	lock, err := net.Listen("tcp", "ADDRESS")
	for ; err != nil; lock, err = net.Listen("tcp", "ADDRESS") {
		time.Sleep(10 * time.Millisecond)
	}
	defer lock.Close()
	time.Sleep(9500 * time.Millisecond)
}
`, "ADDRESS", freeAddress(t)))
			fixture(t, dir, "order.go", orderSource+"\nfunc Top(x int) bool { return x > 7 }\n")
			var warn strings.Builder
			cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 4, Comparison: "boundary", Conventional: true, KilledFindings: true, Warn: &warn,
				Timeout: 12 * time.Second, BaselineTimeout: time.Minute, BaselineTimeoutExplicit: true, TimeoutRecheck: mode, Checkpoint: filepath.Join(t.TempDir(), "run.jsonl")}
			parallel, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: %d survived, %d killed\n%s", mode, parallel.Survived, parallel.Killed, &warn)
			if mode == TimeoutRecheckSerial && (parallel.Survived != 3 || parallel.Killed != 0) {
				t.Errorf("--jobs 4 reports %d survived and %d killed, want 3 and 0", parallel.Survived, parallel.Killed)
			}
			// Whatever that run believed, --jobs 1 must not inherit a false kill.
			cfg.Jobs = 1
			serial, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if serial.Survived != 3 || serial.Killed != 0 {
				t.Errorf("--jobs 1 on the same checkpoint reports %d survived and %d killed, want 3 and 0", serial.Survived, serial.Killed)
			}
		})
	}
}

// The checkpoint of a run with joint kills shows them with --report-only, because they
// are part of its report, but no later run reuses them. Kills that a serial run
// confirmed are reused.
func TestJointKillsInCheckpoints(t *testing.T) {
	skipSlowInShort(t)
	if runtime.GOMAXPROCS(0) < 4 {
		t.Skip("joint runs need four processors")
	}
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/hang\n\ngo 1.26.0\n")
	fixture(t, dir, "hang.go", hangSource)
	fixture(t, dir, "hang_test.go", "package hang\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestLoops(t *testing.T) {\n\ttime.Sleep(500 * time.Millisecond)\n\tif Sum(4) != 6 || Down(3) != 3 {\n\t\tt.Fatal()\n\t}\n}\n")
	var warn strings.Builder
	cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 5, Full: true, Lines: []string{"hang.go:5"}, Warn: &warn, TimeoutRecheck: TimeoutRecheckJoint, ControlSlack: time.Minute,
		Timeout: 5 * time.Second, BaselineTimeout: time.Minute, BaselineTimeoutExplicit: true, KilledFindings: true, Checkpoint: filepath.Join(t.TempDir(), "run.jsonl")}
	run := func(cfg Config) Report {
		t.Helper()
		report, err := Run(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	first := run(cfg)
	found := regexp.MustCompile(`note: (\d+) timeout\(s\) were confirmed side by side.*`).FindStringSubmatch(warn.String())
	if found == nil {
		t.Fatalf("no timeout was confirmed side by side:\n%s", &warn)
	}
	note := found[0]
	joint, err := strconv.Atoi(found[1])
	if err != nil || joint < 2 || first.TimedOut < joint {
		t.Fatalf("%s of %d timeouts were confirmed side by side:\n%s", found[1], first.TimedOut, &warn)
	}
	for _, promise := range []string{"Later runs with the same --checkpoint evaluate them again", "--report-only shows them"} {
		if !strings.Contains(note, promise) {
			t.Errorf("the note does not say %q:\n%s", promise, note)
		}
	}
	rendered := run(Config{Dir: dir, ReportOnly: true, KilledFindings: true, Checkpoint: cfg.Checkpoint})
	if got, want := verdictsOf(rendered), verdictsOf(first); !slices.Equal(got, want) || rendered.TimedOut != first.TimedOut || rendered.Interrupted {
		t.Errorf("--report-only shows %d timed out, %q; the run reported %d, %q", rendered.TimedOut, got, first.TimedOut, want)
	}
	evaluated := first.Killed + first.Survived + first.Rejected
	for _, resumed := range []struct {
		name string
		jobs int
		want int // verdicts taken from the checkpoint
	}{
		{"after the joint run", 1, evaluated - joint},
		{"after the serial run", 5, evaluated},
	} {
		cfg.Jobs = resumed.jobs
		report := run(cfg)
		// --jobs 1 also evaluates kills again that nobody confirmed.
		if report.Resumed > resumed.want || resumed.jobs > 1 && report.Resumed != resumed.want {
			t.Errorf("%s: %d of %d verdicts reused, want %d", resumed.name, report.Resumed, evaluated, resumed.want)
		}
		if got, want := verdictsOf(report), verdictsOf(first); !slices.Equal(got, want) || report.TimedOut != first.TimedOut {
			t.Errorf("%s: %d timed out, %q; the first run reported %d, %q", resumed.name, report.TimedOut, got, first.TimedOut, want)
		}
	}
}
