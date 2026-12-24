package campaign

import "strings"

type SurvivorBreakdown struct {
	Reported   int `json:"reported"`
	Suppressed int `json:"suppressed"`
}

type ShardInfo struct {
	Index uint64 `json:"index"`
	Total uint64 `json:"total"`
}

type WeakenedCheckPreview struct {
	ChangedTestFiles []string `json:"changed_test_files,omitempty"`
	TestPackages     []string `json:"test_packages,omitempty"`
	Note             string   `json:"note,omitempty"`
}

type WeakenedChecksSummary struct {
	Evaluated         int    `json:"evaluated"`
	Weakened          int    `json:"weakened"`
	Incomplete        int    `json:"incomplete"`
	PendingComparison int    `json:"pending_comparison,omitempty"`
	Unevaluated       int    `json:"unevaluated,omitempty"`
	SkippedReason     string `json:"skipped_reason,omitempty"`
}

type WitnessFile struct {
	File string `json:"file"`
	Code string `json:"code"`
}

type BaselinePackageStatus struct {
	Package            string   `json:"package"`
	Status             string   `json:"status"`
	ElapsedSec         float64  `json:"elapsed_seconds,omitempty"`
	Detail             string   `json:"detail,omitempty"`
	Hint               string   `json:"hint,omitempty"`
	FailedTests        []string `json:"failed_tests,omitempty"`
	TimedOutTests      []string `json:"timed_out_tests,omitempty"`
	PanicLines         []string `json:"panic_lines,omitempty"`
	FailureLines       []string `json:"failure_lines,omitempty"`
	OnlyInBaseline     []string `json:"only_in_baseline,omitempty"`
	OnlyInInstrumented []string `json:"only_in_instrumented,omitempty"`
}

type BaselineFailure struct {
	Phase    string                  `json:"phase,omitempty"`
	Kind     string                  `json:"kind"`
	Message  string                  `json:"message"`
	Packages []BaselinePackageStatus `json:"packages,omitempty"`
}

// EvaluationUnsupportedGo marks a run that evaluated nothing because every
// comparison site is in a module whose go directive rules out probes. When other
// modules were evaluated, only Report.UnsupportedGo tells.
const EvaluationUnsupportedGo = "unsupported-go-version"

// UnsupportedGoVersion lists the packages probes skipped because of their go
// directive, and how many comparison sites were therefore not evaluated.
type UnsupportedGoVersion struct {
	Message  string                 `json:"message"`
	Sites    int                    `json:"sites"`
	Packages []UnsupportedGoPackage `json:"packages,omitempty"`
}

type UnsupportedGoPackage struct {
	Package   string `json:"package"`
	GoVersion string `json:"go_version"`
	Sites     int    `json:"sites"`
}

type Capabilities struct {
	ToolVersion        string `json:"tool_version"`
	Runner             string `json:"runner"`
	OperandRecording   bool   `json:"operand_recording"`
	ThresholdSynthesis bool   `json:"threshold_synthesis"`
	Reachability       bool   `json:"reachability"`
}

type Report struct {
	Schema            int                    `json:"schema"`
	Capabilities      *Capabilities          `json:"capabilities,omitempty"`
	Evaluation        string                 `json:"evaluation,omitempty"`
	BaselineFailure   *BaselineFailure       `json:"baseline_failure,omitempty"`
	UnsupportedGo     *UnsupportedGoVersion  `json:"unsupported_go_version,omitempty"`
	Shard             *ShardInfo             `json:"shard,omitempty"`
	Timings           *PhaseTimings          `json:"timings,omitempty"`
	MutantsRun        int                    `json:"mutants_run"`
	Survived          int                    `json:"survived"`
	WeakenedTests     int                    `json:"weakened_tests,omitempty"`
	LikelyEquivalent  int                    `json:"likely_equivalent,omitempty"`
	TimedOut          int                    `json:"timed_out,omitempty"`
	SurvivorBreakdown *SurvivorBreakdown     `json:"survivor_breakdown,omitempty"`
	Suppressed        int                    `json:"suppressed,omitempty"`
	Resumed           int                    `json:"resumed,omitempty"`
	Audited           int                    `json:"audited,omitempty"`
	AuditedIDs        []string               `json:"audited_ids,omitempty"`
	PreviousRuns      int                    `json:"previous_test_runs,omitempty"`
	Sites             int                    `json:"sites"`
	Builds            int                    `json:"instrumented_builds"`
	Replays           int                    `json:"mutation_replays"`
	SourceRuns        int                    `json:"source_runs"`
	Skipped           int                    `json:"replays_avoided"`
	Killed            int                    `json:"killed"`
	Unreached         int                    `json:"unreached"`
	Rejected          int                    `json:"non_viable,omitempty"`
	Incomplete        int                    `json:"incomplete"`
	Interrupted       bool                   `json:"interrupted,omitempty"`
	Unevaluated       int                    `json:"unevaluated,omitempty"`
	KillGraceExited   int                    `json:"kill_grace_exited"`
	KillGraceExpired  int                    `json:"kill_grace_expired"`
	KillGraceUnknown  int                    `json:"kill_grace_unknown,omitempty"`
	WeakenedCheck     *WeakenedCheckPreview  `json:"weakened_check,omitempty"`
	WeakenedChecks    *WeakenedChecksSummary `json:"weakened_checks,omitempty"`
	WitnessFiles      []WitnessFile          `json:"witness_files,omitempty"`
	Findings          []Finding              `json:"findings"`
	WorkspaceDirs     []string               `json:"-"`
	// ProjectDir is the directory findings are relative to when it differs
	// from the --dir the CLI was given (e.g. --report-only resolves the
	// directory recorded in the checkpoint). Empty means cfg.Dir.
	ProjectDir     string          `json:"-"`
	Scoped         bool            `json:"-"`
	EvaluatedIDs   map[string]bool `json:"-"`
	EvaluatedFiles map[string]bool `json:"-"`
}

func (r *Report) Reconcile() {
	reported := 0
	weakened := 0
	likelyEquiv := 0
	for _, f := range r.Findings {
		if isGapStatus(f.Status) {
			reported++
			if f.Status == "weakened-test" {
				weakened++
			}
			if f.LikelyEquivalent != nil {
				likelyEquiv++
			}
		}
	}
	r.WeakenedTests = weakened
	r.LikelyEquivalent = likelyEquiv
	r.Survived = reported + r.Suppressed
	r.MutantsRun = r.Killed + r.Survived
	r.SurvivorBreakdown = &SurvivorBreakdown{
		Reported:   reported,
		Suppressed: r.Suppressed,
	}
}

// IsGapStatus reports whether a finding status is a confirmed testing gap
// (counted in Survived, gated by exit code 2 and recorded by --write-baseline).
func IsGapStatus(status string) bool {
	return isGapStatus(status)
}

func isGapStatus(status string) bool {
	switch status {
	case "input-gap", "assertion-gap", "source-survivor", "untested-change", "weakened-test":
		return true
	}
	return false
}

type Finding struct {
	ID           string `json:"id,omitempty"`
	LegacyID     string `json:"-"`
	IdentityFile string `json:"-"`
	Status       string `json:"status"`
	Evidence     string `json:"evidence,omitempty"`
	File         string `json:"file"`
	Line         int    `json:"line"`
	Column       int    `json:"column"`
	StartLine    int    `json:"-"`
	EndLine      int    `json:"end_line,omitempty"`
	Expression   string `json:"expression,omitempty"`
	// Mutation is the replacement text. It is empty for rules that delete code,
	// so JSON always has the key; MutationText describes those cases.
	Mutation        string   `json:"mutation"`
	Rule            string   `json:"rule,omitempty"`
	RuleCategory    string   `json:"rule_category,omitempty"`
	PkgQualifier    string   `json:"pkg_qualifier,omitempty"`
	Detail          string   `json:"detail,omitempty"`
	Packages        []string `json:"packages,omitempty"`
	Tests           []string `json:"tests,omitempty"`
	Interval        []string `json:"threshold_interval,omitempty"`
	DisplayInterval []string `json:"display_interval,omitempty"`
	Witness         *Witness `json:"witness,omitempty"`
	// Observed is an input that tests already pass and that tells an assertion
	// gap apart. Reports show it only once --suggest-assertions named the tests.
	Observed         *Witness          `json:"-"`
	SourceWitness    *SourceWitness    `json:"source_witness,omitempty"`
	LikelyEquivalent *LikelyEquivalent `json:"likely_equivalent,omitempty"`
}

// LikelyEquivalent annotates a surviving gap that matches a common near-equivalent
// pattern with a rationale, optional counterexample, and a copy-pasteable ignore comment.
type LikelyEquivalent struct {
	Reason         string `json:"reason"`
	Counterexample string `json:"counterexample,omitempty"`
	IgnoreHint     string `json:"ignore_hint"`
}

// MutationText returns the replacement text, or what the rule did when it only
// deletes code. It is empty for findings that describe no mutation.
func (f Finding) MutationText() string {
	switch strings.TrimSpace(f.Mutation) {
	case "", ";": // A deleted labelled statement leaves the semicolon.
		switch f.Rule {
		case "statement-remove", "guard-outcome":
			return "(delete statement)"
		case "empty-block":
			return "(empty block)"
		case "empty-case":
			return "(empty case)"
		}
	}
	return f.Mutation
}

func (f Finding) spanLines() (int, int) {
	start, end := f.StartLine, f.EndLine
	if start <= 0 {
		start = f.Line
	}
	if end < start {
		end = max(start, f.Line)
	}
	return start, end
}

type Witness struct {
	Input        string `json:"input"`
	DisplayInput string `json:"display_input,omitempty"`
	Operand      string `json:"operand"`
	Original     bool   `json:"original"`
	Mutant       bool   `json:"mutant"`
	Call         string `json:"call,omitempty"`
	Code         string `json:"code,omitempty"`
	Verified     bool   `json:"verified"`
}
