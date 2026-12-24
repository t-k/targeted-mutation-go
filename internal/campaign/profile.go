package campaign

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

// ruleInfo describes a rule for --list-rules. The rule names are API: baselines,
// ignore comments and configuration files hold them.
type ruleInfo struct {
	name, group, description string
	categories               []string
	// targeted marks the rules of the default profile. A partial one covers
	// more with --full.
	targeted, partial bool
	// uncategorized marks a rule with categories that has other edits with --full.
	uncategorized bool
}

var ruleCatalogue = []ruleInfo{
	{name: "boundary", group: "comparison", targeted: true, description: "move the edge of a comparison: < and <=, > and >="},
	{name: "negation", group: "comparison", targeted: true, description: "negate a comparison: == and !=, < and >="},
	{name: "threshold", group: "comparison", targeted: true, description: "shift a comparison by the smallest step that changes an observed result"},
	{name: "margin", group: "comparison", targeted: true, description: "shift an integer comparison by one"},

	{name: "source-operator", group: "operators", targeted: true, partial: true, categories: target.OperatorCategories, uncategorized: true,
		description: "swap && and ||, + and -, * and /, % and *, and == and != where no comparison rule applies"},
	{name: "operator-grouping", group: "operators", targeted: true, partial: true, categories: target.OperatorCategories,
		description: "source-operator with parentheses that keep the operands"},
	{name: "boolean-operand", group: "logic", targeted: true, partial: true, description: "drop one operand of && or ||"},
	{name: "remove-not", group: "logic", targeted: true, description: "remove !"},
	{name: "condition-negation", group: "logic", targeted: true, partial: true, description: "negate the condition of an if statement"},
	{name: "guard-outcome", group: "guards", targeted: true, description: "remove the return, break or continue that ends an if body"},
	{name: "return-boolean", group: "returns", targeted: true, partial: true, description: "return the other boolean"},
	{name: "return-nil", group: "returns", targeted: true, partial: true, description: "return nil instead of an error or a pointer"},
	{name: "min-max", group: "order and collections", targeted: true, description: "swap min and max, also of math and slices"},
	{name: "sequence-end", group: "order and collections", targeted: true, description: "take the other end of a slice or string: x[0] and x[len(x)-1], x[1:] and x[:len(x)-1]"},
	{name: "sort-order", group: "order and collections", targeted: true, description: "reverse a sort of sort or slices"},

	{name: "affix-contains", group: "calls", description: "match a prefix or suffix anywhere"},
	{name: "affix-end", group: "calls", description: "swap prefix and suffix functions"},
	{name: "replacement-count", group: "calls", description: "swap Replace of one and of all"},
	{name: "rounding-mode", group: "calls", description: "use another rounding function"},
	{name: "search-direction", group: "calls", description: "swap Index and LastIndex"},
	{name: "integer-rounding-order", group: "calls", description: "multiply before or after an integer division"},
	{name: "errorf-unwrap", group: "calls", description: "stop wrapping an error with %w"},
	{name: "boolean-literal", group: "literals", description: "flip true and false"},
	{name: "integer-step", group: "literals", description: "change an integer literal by one"},
	{name: "float-step", group: "literals", description: "change a floating-point literal"},
	{name: "string-literal", group: "literals", categories: []string{"messages"}, uncategorized: true, description: "change a string literal"},
	{name: "slice-element-remove", group: "literals", description: "remove an element of a composite literal"},
	{name: "condition-constant", group: "statements", description: "fix a condition to true or false"},
	{name: "error-check", group: "statements", description: "never take an err != nil branch"},
	{name: "discard-assignment", group: "statements", description: "discard an assigned value"},
	{name: "empty-block", group: "statements", description: "empty a block"},
	{name: "empty-case", group: "statements", description: "empty a case"},
	{name: "range-break", group: "statements", description: "stop a range loop at once"},
	{name: "statement-remove", group: "statements", targeted: true, partial: true, description: "delete a statement; without --full only a panic that ends an if body"},
	{name: "return-zero", group: "returns", description: "return the zero value"},

	{name: "revert", group: "changes", description: "restore a Git hunk (--undo-changes)"},
	{name: "weakened-test", group: "changes", description: "a mutant of another rule that only the tests of --since kill"},
}

var comparisonRules = []string{"boundary", "negation", "threshold", "margin"}

var knownRules = func() []string {
	var names []string
	for _, rule := range ruleCatalogue {
		names = append(names, rule.name)
	}
	slices.Sort(names)
	return names
}()

func ruleNamed(name string) (ruleInfo, bool) {
	i := slices.IndexFunc(ruleCatalogue, func(rule ruleInfo) bool { return rule.name == name })
	if i < 0 {
		return ruleInfo{}, false
	}
	return ruleCatalogue[i], true
}

// ProfileCoversRule reports whether the default profile finds every mutant of
// the rule, so that a baseline entry it does not confirm is out of date.
func ProfileCoversRule(name string) bool {
	rule, ok := ruleNamed(name)
	return ok && rule.targeted && !rule.partial
}

// WriteRules lists the rules for --list-rules, one line each. The first field
// of a rule's line is its name.
func WriteRules(out io.Writer) error {
	var text strings.Builder
	section := func(title string, include func(ruleInfo) bool) {
		text.WriteString(title + "\n")
		for _, rule := range ruleCatalogue {
			if !include(rule) {
				continue
			}
			fmt.Fprintf(&text, "  %-23s %-22s %s", rule.name, rule.group, rule.description)
			if rule.partial {
				text.WriteString(" (more with --full)")
			}
			if len(rule.categories) != 0 {
				fmt.Fprintf(&text, " [categories: %s]", strings.Join(rule.categories, ", "))
			}
			text.WriteString("\n")
		}
	}
	section("Rules of the default profile (targeted):", func(r ruleInfo) bool { return r.targeted })
	section("Added by --full and --source-only:", func(r ruleInfo) bool { return !r.targeted && r.group != "changes" })
	section("Checks of changes since --since:", func(r ruleInfo) bool { return r.group == "changes" })
	text.WriteString("Select rules with --rule RULE or --rule RULE:CATEGORY, and leave rules out with --exclude-rule (both repeatable).\n")
	text.WriteString("Comparisons only: --rule " + strings.Join(comparisonRules, " --rule ") + "\n")
	_, err := io.WriteString(out, text.String())
	return err
}

func validateRules(flag string, rules []string) error {
	for _, raw := range rules {
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("invalid %s %q: rule name must not be empty", flag, raw)
		}
		base, category, hasCategory := strings.Cut(raw, ":")
		rule, known := ruleNamed(base)
		if !known {
			if suggestion := closestString(base, knownRules); suggestion != "" {
				return fmt.Errorf("unknown %s %q; did you mean %q?", flag, raw, suggestion)
			}
			return fmt.Errorf("unknown %s %q", flag, raw)
		}
		if hasCategory && !slices.Contains(rule.categories, category) {
			if len(rule.categories) > 0 {
				return fmt.Errorf("unknown category %q for %s %q (supported: %s)", category, flag, base, strings.Join(rule.categories, ", "))
			}
			return fmt.Errorf("rule %q does not support categories in %s %q", base, flag, raw)
		}
	}
	return nil
}

// validateSelectedRules also refuses a --rule that the profile never applies.
// Without that, a run that checked nothing would pass.
func validateSelectedRules(cfg Config) error {
	if err := validateRules("--rule", cfg.Rules); err != nil {
		return err
	}
	for _, raw := range cfg.Rules {
		name, _, _ := strings.Cut(raw, ":")
		rule, _ := ruleNamed(name)
		comparison := slices.Contains(comparisonRules, name)
		var needs string
		switch {
		case name == "weakened-test":
			return fmt.Errorf("--rule %s: this check repeats the mutants of the other rules; select those (--no-weakened-tests turns it off)", raw)
		case name == "revert":
			if !cfg.UndoChanges {
				needs = "--undo-changes"
			}
		case comparison && cfg.SourceOnly:
			return fmt.Errorf("--rule %s needs probes, which --source-only turns off; select source-operator:comparison instead", raw)
		case comparison && cfg.Conventional && name != "boundary" && name != "negation":
			return fmt.Errorf("--rule %s is incompatible with --conventional, which runs boundary and negation only", raw)
		case comparison && !cfg.allComparisons() && name != cfg.Comparison:
			return fmt.Errorf("--rule %s is incompatible with --comparison %s", raw, cfg.Comparison)
		case comparison || cfg.Full || cfg.SourceOnly:
		case !rule.targeted || strings.HasSuffix(raw, ":bitwise"):
			needs = "--full or --source-only"
		case cfg.Conventional:
			return fmt.Errorf("--rule %s is incompatible with --conventional, which runs boundary and negation only; add --full", raw)
		case !cfg.allComparisons():
			return fmt.Errorf("--rule %s is incompatible with --comparison %s, which runs comparison rules only; add --full", raw, cfg.Comparison)
		}
		if needs != "" {
			return fmt.Errorf("--rule %s needs %s", raw, needs)
		}
	}
	if len(cfg.Rules) != 0 && !slices.ContainsFunc(cfg.Rules, cfg.leavesSelected) {
		return fmt.Errorf("--exclude-rule %s leaves nothing of --rule %s", strings.Join(cfg.ExcludeRules, " --exclude-rule "), strings.Join(cfg.Rules, " --rule "))
	}
	return nil
}

// leavesSelected reports whether --exclude-rule leaves a part of an entry of
// --rule that the profile applies.
func (cfg Config) leavesSelected(selected string) bool {
	name, _, hasPart := strings.Cut(selected, ":")
	if slices.Contains(cfg.ExcludeRules, name) || slices.Contains(cfg.ExcludeRules, selected) {
		return false
	}
	rule, _ := ruleNamed(name)
	full := cfg.Full || cfg.SourceOnly
	if hasPart || len(rule.categories) == 0 || full && rule.uncategorized {
		return true
	}
	return slices.ContainsFunc(rule.categories, func(category string) bool {
		return (full || category != "bitwise") && !slices.Contains(cfg.ExcludeRules, name+":"+category)
	})
}

func (cfg Config) allComparisons() bool {
	return cfg.Comparison == "" || cfg.Comparison == "all"
}

// selectsRule applies --rule and --exclude-rule to a mutant. The category is
// empty if it has none, and RULE:CATEGORY does not select it then.
func (cfg Config) selectsRule(name, category string) bool {
	matches := func(selected string) bool {
		return selected == name || category != "" && selected == name+":"+category
	}
	return !slices.ContainsFunc(cfg.ExcludeRules, matches) &&
		(len(cfg.Rules) == 0 || slices.ContainsFunc(cfg.Rules, matches))
}

// appliesRule reports whether --rule and --exclude-rule leave any part of the
// rule.
func (cfg Config) appliesRule(name string) bool {
	if len(cfg.Rules) == 0 {
		return !slices.Contains(cfg.ExcludeRules, name)
	}
	return slices.ContainsFunc(cfg.Rules, func(selected string) bool {
		base, _, _ := strings.Cut(selected, ":")
		return base == name && cfg.leavesSelected(selected)
	})
}

// broad reports whether the run applies the default profile beyond comparisons.
// Options that select comparisons turn the other rules off, and with them the
// probes they need.
func (cfg Config) broad() bool {
	if cfg.Full || cfg.SourceOnly || cfg.Conventional || !cfg.allComparisons() {
		return false
	}
	return slices.ContainsFunc(ruleCatalogue, func(rule ruleInfo) bool {
		return rule.targeted && !slices.Contains(comparisonRules, rule.name) && cfg.appliesRule(rule.name)
	})
}

// countsSite reports whether the report counts the site and lists it as
// unreached. With --full only the comparisons are sites; the other probes
// belong to source mutations.
func (s *session) countsSite(site *target.Site) bool {
	return !site.IsSchemata() || s.cfg.broad()
}

// selectSites drops the sites that no selected rule uses.
func (s *session) selectSites(file *target.File) {
	if !s.cfg.broad() && len(s.cfg.Rules) == 0 {
		return
	}
	used := make(map[*target.Site]bool)
	for i := range file.Edits {
		if edit := &file.Edits[i]; edit.Site != nil && s.cfg.selectsRule(edit.Kind, edit.Category) {
			used[edit.Site] = true
		}
	}
	comparisons := slices.ContainsFunc(comparisonRules, s.cfg.appliesRule)
	file.Sites = slices.DeleteFunc(file.Sites, func(site *target.Site) bool {
		return !used[site] && !(comparisons && !site.IsSchemata() && !site.String)
	})
}

// needsCoverage reports whether some edit depends on the coverage profile of the
// baseline. A probe already tells the default profile which tests reach it.
func (s *session) needsCoverage() bool {
	if !s.cfg.broad() {
		return len(s.sources) > 0
	}
	return slices.ContainsFunc(s.sources, func(job sourceJob) bool { return job.edit == nil || job.edit.Site == nil })
}

// unreachedEdit reports whether the tests cannot run the edited code, for an
// edit without a probe that the default profile would have to compile.
func (s *session) unreachedEdit(job sourceJob, baseline commandResult) bool {
	if s.subprocessTestedPkgs[job.pkgPath] || job.edit == nil {
		return false
	}
	if len(s.testPkgsForTarget) > 0 && len(s.virtualDirs) == 0 && len(s.cfg.TestPatterns) == 0 &&
		job.pkgPath != "" && len(s.relevantTestPackages(job.pkgPath, baseline)) == 0 {
		return true
	}
	return s.coverage.isUncovered(job.pkgPath, job.edit.File, job.edit.StartLine, job.edit.Column, job.edit.EndLine)
}

// runsUnreached reports whether the mutants of a site run although no test
// binary reached it. A child process that the tests build has no probes, so it
// may reach the site unseen. The run of the source edits then gives a verdict,
// and the site is not reported as unreached.
func (s *session) runsUnreached(site *target.Site) bool {
	return s.cfg.broad() && (site.IsSchemata() || site.String) && s.siteSubprocessTested(site)
}

// setAsideUnreached keeps the default profile from running mutants of code that
// no test reached. plan has reported those that share a probe site; the others
// are reported here. They stay candidates for the previous tests of --since.
func (s *session) setAsideUnreached(report *Report, reached [][]*consumer, baseline commandResult) {
	if !s.cfg.broad() {
		return
	}
	var runnable []sourceJob
	for _, job := range s.sources {
		switch {
		case job.edit != nil && job.edit.Site != nil:
			if len(reached[job.edit.Site.ID]) != 0 || s.runsUnreached(job.edit.Site) {
				runnable = append(runnable, job)
				continue
			}
		case s.unreachedEdit(job, baseline):
			f := unreachedSource(job)
			s.unreachedSources = append(s.unreachedSources, f)
			s.recordFinding(report, f, false)
		default:
			runnable = append(runnable, job)
			continue
		}
		s.untestedSources = append(s.untestedSources, job)
	}
	s.sources = runnable
}

func unreachedSource(job sourceJob) Finding {
	f := job.finding
	f.Status, f.Evidence = "unreached", "coverage-unreached"
	return f
}

// countSites returns the number of places the report covers: the probe sites,
// and in the default profile also the edits without one.
func (s *session) countSites(include func(file string, start, end int) bool) int {
	count := 0
	for _, site := range s.sites {
		if s.countsSite(site) && include(site.File, site.StartLine, site.EndLine) {
			count++
		}
	}
	if s.cfg.broad() {
		for _, job := range slices.Concat(s.sources, s.untestedSources) {
			if job.edit != nil && job.edit.Site == nil && include(job.edit.File, job.edit.StartLine, job.edit.EndLine) {
				count++
			}
		}
	}
	return count
}

// probedEditCost estimates the test time of an edit that a probe switches on. runs
// is false if the baseline observations already decide it.
func (s *session) probedEditCost(job sourceJob, reached []*consumer, baseline commandResult, fallback time.Duration) (cost time.Duration, runs bool) {
	site := job.edit.Site
	always := s.cfg.VerifySurvivors || s.subprocessTestedPkgs[job.pkgPath]
	for _, bin := range reached {
		seen := bin.seen[site.ID]
		infects := site.IsSchemata() && schemataInfects(site, job.edit.ArithOp, seen)
		if !site.IsSchemata() {
			candidate := analysis.Candidate{Op: job.edit.Operator, Pivot: job.edit.Pivot, Shift: job.edit.Shift, Float: site.Float}
			infects = candidate.Infects(site.Op, seen)
		}
		if !infects && !always {
			continue
		}
		runs = true
		if elapsed := baseline.pkgElapsed[bin.pkg]; elapsed > 0 {
			cost += elapsed
		} else {
			cost += fallback
		}
	}
	return cost, runs
}
