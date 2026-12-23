package campaign

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// A panic in a goroutine ends the test binary without a "--- FAIL" line, so all
// unfinished tests look alike, including hundreds that only wait in t.Parallel.
// crashCulprits tells the test that crashed from these bystanders.

// crashStack is the state of reading the first goroutine printed after a crash,
// which is the one that crashed.
type crashStack struct {
	dumps int
	test  string
}

// testFrame matches a stack line of a top-level test function, one of its
// closures, or a goroutine it started. Dots in the last element of a package path
// are escaped, so the first dot ends the path.
var testFrame = regexp.MustCompile(`^(?:created by )?(?:[^\s()]*/)?[^\s()/.]+\.((?:Test|Example|Fuzz)[^\s().\[]*)(?:[.(\[ ]|$)`)

func (o *commandOutput) noteCrashStack(pkg, line string) {
	if !o.crashed || !o.direct && !o.crashedByPkg[pkg] {
		return
	}
	if o.crashStacks == nil {
		o.crashStacks = make(map[string]*crashStack)
	}
	stack := o.crashStacks[pkg]
	if stack == nil {
		stack = &crashStack{}
		o.crashStacks[pkg] = stack
	}
	line = strings.TrimRight(line, "\r\n")
	if stackHeader.MatchString(line) {
		stack.dumps++
		return
	}
	if stack.dumps != 1 || stack.test != "" {
		return
	}
	if match := testFrame.FindStringSubmatch(line); match != nil {
		stack.test = match[1]
	}
}

func (o *commandOutput) markPaused(pkg, test string, paused bool) {
	if o.pausedTests == nil {
		o.pausedTests = make(map[string]bool)
	}
	o.pausedTests[pkg+"\x00"+test] = paused
}

// crashCulprits returns the top-level tests that crashed: the test on the stack
// of the crash, or else the only one that was running. It returns nil if several
// tests were running in a package and the stack names none of them.
func (o *commandOutput) crashCulprits() []string {
	unfinished := make(map[string][]string)
	started := o.startedByPkg
	if o.direct {
		unfinished[""] = o.inflightTests()
		started = map[string][]string{"": o.startedTests}
	} else {
		for pkg, state := range o.packages {
			if tests := o.inflightForPkg(pkg); state == "fail" && len(tests) != 0 {
				unfinished[pkg] = tests
			}
		}
	}
	var culprits []string
	for _, pkg := range slices.Sorted(maps.Keys(unfinished)) {
		if stack := o.crashStacks[pkg]; stack != nil && slices.Contains(started[pkg], stack.test) {
			culprits = append(culprits, stack.test)
			continue
		}
		running := slices.DeleteFunc(topLevelTests(unfinished[pkg]), func(name string) bool { return o.pausedTests[pkg+"\x00"+name] })
		if len(running) != 1 {
			return nil
		}
		culprits = append(culprits, running...)
	}
	return topLevelTests(culprits)
}
