package campaign

import (
	"math"
	"time"
)

// PhaseTimings is the wall-clock time of each phase in seconds. Phases run one
// after another; work within a phase is parallel. A phase that did not run is 0,
// and Total also covers the work between phases.
type PhaseTimings struct {
	// Discover ends when the first test starts: package loading, Git scope,
	// checkpoint fingerprint.
	Discover float64 `json:"discover_seconds"`
	// Baseline is the ordinary go test run.
	Baseline float64 `json:"baseline_seconds"`
	// Build is the instrumented build and its baseline run.
	Build float64 `json:"build_seconds"`
	// Probe is the replay of comparison mutants in the instrumented binaries.
	Probe float64 `json:"probe_seconds"`
	// Source is the evaluation of source mutants.
	Source float64 `json:"source_seconds"`
	// Recheck is the serial confirmation of parallel verdicts and timeouts.
	Recheck float64 `json:"recheck_seconds"`
	Audit   float64 `json:"audit_seconds"`
	// PreviousTests is the --since comparison with the previous tests.
	PreviousTests float64 `json:"previous_tests_seconds"`
	// Witness covers --suggest-assertions and --verify-witnesses.
	Witness float64 `json:"witness_seconds"`
	Total   float64 `json:"total_seconds"`
}

// phaseClock attributes elapsed time to one phase at a time.
type phaseClock struct {
	timings         PhaseTimings
	began, switched time.Time
	current         *float64
}

func newPhaseClock() *phaseClock {
	now := time.Now()
	clock := &phaseClock{began: now, switched: now}
	clock.current = &clock.timings.Discover
	return clock
}

// enter ends the current phase and starts the given one; nil starts work that
// only counts in the total.
func (c *phaseClock) enter(phase *float64) {
	now := time.Now()
	if c.current != nil {
		*c.current += now.Sub(c.switched).Seconds()
	}
	c.current, c.switched = phase, now
}

// enterIf starts the given phase if it has work to do, so the time of a phase
// that did not run stays exactly 0.
func (c *phaseClock) enterIf(hasWork bool, phase *float64) {
	if !hasWork {
		phase = nil
	}
	c.enter(phase)
}

func (c *phaseClock) finish() *PhaseTimings {
	c.enter(nil)
	c.timings.Total = c.switched.Sub(c.began).Seconds()
	result := c.timings
	for _, seconds := range []*float64{&result.Discover, &result.Baseline, &result.Build, &result.Probe, &result.Source,
		&result.Recheck, &result.Audit, &result.PreviousTests, &result.Witness, &result.Total} {
		*seconds = math.Round(*seconds*1e6) / 1e6
	}
	return &result
}
