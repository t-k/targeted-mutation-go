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

// crashCulprits returns the top-level tests that crashed: the unfinished test on
// the stack of the crash, or else the only unfinished one. Tests that wait in
// t.Parallel count as unfinished, because a goroutine they started before may have
// crashed. culprits is nil if any package leaves the choice open. finished then
// holds the tests on the stack that were over already, whose goroutine crashed
// while others ran.
func (o *commandOutput) crashCulprits() (culprits, finished []string) {
	unfinished := make(map[string][]string)
	started := o.startedByPkg
	if o.direct {
		unfinished[""] = o.inflightTests()
		started = map[string][]string{"": o.startedTests}
	} else {
		for pkg, state := range o.packages {
			if state == "fail" {
				unfinished[pkg] = o.inflightForPkg(pkg)
			}
		}
	}
	unknown := false
	for _, pkg := range slices.Sorted(maps.Keys(unfinished)) {
		inflight, named := topLevelTests(unfinished[pkg]), ""
		if stack := o.crashStacks[pkg]; stack != nil {
			named = stack.test
		}
		switch {
		case slices.Contains(inflight, named):
			culprits = append(culprits, named)
		case named == "" && len(inflight) == 1:
			culprits = append(culprits, inflight...)
		default:
			unknown = true
			if slices.Contains(started[pkg], named) {
				finished = append(finished, named)
			}
		}
	}
	if unknown {
		return nil, topLevelTests(finished)
	}
	return topLevelTests(culprits), nil
}
