package campaign

import (
	"context"
	"fmt"
	"strings"
)

// maxBatchPatternBytes bounds the -test.run expression of one batch. Windows
// limits a whole command line to 32 KiB, and long expressions compile slowly.
const maxBatchPatternBytes = 16 * 1024

// siteObservation is what a run of selected tests showed about a site.
type siteObservation uint8

const (
	siteUnconfirmed siteObservation = iota // the run failed, or a selected test did not pass
	siteClean                              // the tests passed without a value the mutant changes
	siteInfected                           // the tests passed and produced such a value
)

// testNode is a test in the tree that the "/" in subtest names forms.
type testNode struct {
	name     string
	children []*testNode
}

// testTree returns the top-level tests of the sorted leaf test names.
func testTree(leaves []string) []*testNode {
	root := &testNode{}
	for _, leaf := range leaves {
		at := root
		for end := 0; end < len(leaf); {
			next := strings.IndexByte(leaf[end:], '/')
			if next < 0 {
				end = len(leaf)
			} else {
				end += next
			}
			name := leaf[:end]
			if last := len(at.children) - 1; last < 0 || at.children[last].name != name {
				at.children = append(at.children, &testNode{name: name})
			}
			at = at.children[len(at.children)-1]
			end++
		}
	}
	return root.children
}

func (n *testNode) leaves() []string {
	if len(n.children) == 0 {
		return []string{n.name}
	}
	var names []string
	for _, child := range n.children {
		names = append(names, child.leaves()...)
	}
	return names
}

// examinationCost is the largest number of trials it takes to examine every
// test one by one.
func examinationCost(tests []*testNode) int {
	cost := len(tests)
	for _, test := range tests {
		cost += examinationCost(test.children)
	}
	return cost
}

// batchPattern selects tests, which must have the same parent. It returns false
// when the expression would be too long for one run.
func batchPattern(tests []*testNode) (string, bool) {
	names := make([]string, len(tests))
	parent := ""
	for i, test := range tests {
		at := strings.LastIndexByte(test.name, '/')
		if at >= 0 {
			parent = test.name[:at]
		}
		names[i] = test.name[at+1:]
	}
	pattern := exactTestsPattern(names)
	if parent != "" {
		pattern = exactTestPattern(parent) + "/" + pattern
	}
	return pattern, len(pattern) <= maxBatchPatternBytes
}

// assertionSearch looks for the tests that make a mutant change the value of a
// site. It examines every test when the remaining trials allow it. Otherwise it
// runs halves of the tests together and drops those that leave the site clean,
// so one test among N takes about log2(N) trials.
type assertionSearch struct {
	ctx        context.Context
	trials     int
	limit      int
	stopped    bool
	exhaustive bool
	// observe runs the tests that pattern selects. leaves are the tests that
	// must pass for the result to count.
	observe func(pattern string, leaves []string) siteObservation
	// suggest runs one test and records it when it is a suggestion.
	suggest func(name string) siteObservation
}

func (a *assertionSearch) run(tests []*testNode) {
	a.exhaustive = examinationCost(tests) <= a.limit-a.trials
	a.scan(tests, false)
}

// stopReason is empty when every candidate test was examined or dropped.
func (a *assertionSearch) stopReason() string {
	switch {
	case !a.stopped:
		return ""
	case a.ctx.Err() != nil:
		return "time budget exhausted"
	}
	return fmt.Sprintf("trial limit %d reached", a.limit)
}

func (a *assertionSearch) spend() bool {
	if a.stopped || a.trials >= a.limit || a.ctx.Err() != nil {
		a.stopped = true
		return false
	}
	a.trials++
	return true
}

// scan searches sibling tests. infected says that a run of all of them already
// changed the site. The result only guides the order of further runs; a test is
// dropped only when its own batch passed and left the site clean.
func (a *assertionSearch) scan(tests []*testNode, infected bool) siteObservation {
	switch {
	case len(tests) == 0:
		return siteClean
	case len(tests) == 1:
		return a.examine(tests[0], infected)
	case a.exhaustive:
		result := siteClean
		for _, test := range tests {
			result = combineObservations(result, a.examine(test, false))
		}
		return result
	}
	if !infected {
		if pattern, ok := batchPattern(tests); ok {
			if !a.spend() {
				return siteUnconfirmed
			}
			var leaves []string
			for _, test := range tests {
				leaves = append(leaves, test.leaves()...)
			}
			seen := a.observe(pattern, leaves)
			if seen == siteClean {
				return siteClean
			}
			infected = seen == siteInfected
		}
	}
	half := len(tests) / 2
	first := a.scan(tests[:half], false)
	// If the first half did not change the site, the second half did.
	second := a.scan(tests[half:], infected && first == siteClean)
	return combineObservations(first, second)
}

func combineObservations(a, b siteObservation) siteObservation {
	switch {
	case a == siteInfected || b == siteInfected:
		return siteInfected
	case a == siteClean && b == siteClean:
		return siteClean
	}
	return siteUnconfirmed
}

// examine checks one test. When a parent changes the site before its subtests
// run, the parent is the suggestion: every subtest would show the same change.
func (a *assertionSearch) examine(test *testNode, infected bool) siteObservation {
	if !a.spend() {
		return siteUnconfirmed
	}
	if len(test.children) == 0 {
		return a.suggest(test.name)
	}
	switch a.observe(exactTestPattern(test.name)+"/^$", nil) {
	case siteInfected:
		if a.spend() {
			a.suggest(test.name)
		}
		return siteInfected
	case siteUnconfirmed:
		return siteUnconfirmed
	}
	return a.scan(test.children, infected)
}
