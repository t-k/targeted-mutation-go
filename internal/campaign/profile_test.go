package campaign

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every row of the model is one function with one mutant of interest.
func TestTargetedProfilePICT(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	type mutant struct {
		rule, before, after string
		function            string // everything behind the name
		same, differ        string // arguments
		want                string // the condition that kills the mutant when not met
	}
	mutants := map[string]mutant{
		"logical":        {"source-operator", "&&", "||", "(a, b bool) bool { return a && b }", "true, true", "true, false", "!%s"},
		"operand":        {"boolean-operand", "a", "true", "(a, b bool) bool { return a && b }", "true, true", "false, true", "!%s"},
		"not":            {"remove-not", "!a", "a", "(a bool) bool { return !a }", "", "true", "!%s"},
		"condition":      {"condition-negation", "a", "!(a)", "(a bool) int { if a { return 1 }; return 2 }", "", "true", "%s == 1"},
		"arithmetic":     {"source-operator", "+", "-", "(a, b int) int { return a + b }", "1, 0", "1, 2", "%s == 3"},
		"compound":       {"source-operator", "+=", "-=", "(a, b int) int { a += b; return a }", "1, 0", "1, 2", "%s == 3"},
		"nil":            {"source-operator", "!=", "==", "(err error) bool { return err != nil }", "", "nil", "!%s"},
		"return-nil":     {"return-nil", "err", "nil", "(err error) error { return err }", "nil", `errors.New("x")`, "%s != nil"},
		"return-boolean": {"return-boolean", "true", "false", "() bool { return true }", "", "", "%s"},
		"min-max":        {"min-max", "min", "max", "(a, b int) int { return min(a, b) }", "1, 1", "1, 2", "%s == 1"},
		"sequence-end":   {"sequence-end", "xs[0]", "xs[len(xs)-1]", "(xs []int) int { return xs[0] }", "[]int{1}", "[]int{1, 2}", "%s == 1"},
		"sort-order":     {"sort-order", "slices.Sort(xs)", "slices.Sort(xs); slices.Reverse(xs)", "(xs []int) int { slices.Sort(xs); return xs[0] }", "[]int{1}", "[]int{2, 1}", "%s == 1"},
		"guard":          {"guard-outcome", "return 1", "", "(a bool) int { if a { return 1 }; return 2 }", "", "true", "%s == 1"},
	}
	rows := loadPICTTable(t, "broad-targeted.tsv", "Rule", "Route", "Seen", "Mode")
	for _, mode := range []string{"default", "verified"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var code, tests strings.Builder
			code.WriteString("package profile\n\nimport \"slices\"\n\nvar _ = slices.Sort[[]int]\n")
			tests.WriteString("package profile\n\nimport (\n\t\"errors\"\n\t\"testing\"\n)\n\nvar _ = errors.New\n\nfunc TestRows(t *testing.T) {\n")
			lines := make(map[int][]string)
			sources := 0
			for i, row := range rows {
				if row[3] != mode {
					continue
				}
				m := mutants[row[0]]
				if row[1] == "source" {
					code.WriteString("\n//go:noinline") // a directive keeps the function as it is
				}
				fmt.Fprintf(&code, "\nfunc F%d%s\n", i, m.function)
				lines[strings.Count(code.String(), "\n")] = row
				call := fmt.Sprintf("F%d(%s)", i, m.differ)
				switch row[2] {
				case "same":
					fmt.Fprintf(&tests, "\tF%d(%s)\n", i, m.same)
				case "weak":
					fmt.Fprintf(&tests, "\t%s\n", call)
				case "killed":
					fmt.Fprintf(&tests, "\tif !("+m.want+") {\n\t\tt.Error(%d)\n\t}\n", call, i)
				}
				if row[1] == "source" && row[2] != "unreached" {
					sources++
				}
			}
			tests.WriteString("}\n")
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/profile\n\ngo 1.26.0\n")
			fixture(t, dir, "profile.go", code.String())
			fixture(t, dir, "profile_test.go", tests.String())
			report, err := Run(t.Context(), Config{Dir: dir, Jobs: 4, VerifySurvivors: mode == "verified", KilledFindings: true, ShowUnreached: true})
			if err != nil {
				t.Fatal(err)
			}
			if report.SourceRuns < sources {
				t.Errorf("%d source runs for at least %d mutants without a probe", report.SourceRuns, sources)
			}
			for line, row := range lines {
				m := mutants[row[0]]
				var got, unreached *Finding
				for i := range report.Findings {
					f := &report.Findings[i]
					if f.Line != line {
						continue
					}
					if f.Status == "unreached" {
						unreached = f
					}
					if f.Rule == m.rule && f.Expression == m.before && f.Mutation == m.after {
						got = f
					}
				}
				status, evidence := "source-survivor", "replayed"
				switch {
				case row[2] == "unreached":
					if unreached == nil || row[1] == "probe" && got != nil || row[1] == "source" && (got == nil || got.Evidence != "coverage-unreached") {
						t.Errorf("%v: got %+v, unreached %+v", row, got, unreached)
					}
					continue
				case row[2] == "killed":
					status = "killed"
				case row[2] == "same" && mode == "default":
					evidence = "observed"
				}
				if row[1] == "source" {
					evidence = "source-replay"
				}
				if got == nil || got.Status != status || got.Evidence != evidence || unreached != nil {
					t.Errorf("%v: got %+v, want %s %s", row, got, status, evidence)
				}
			}
		})
	}
}

// Probes and source edits have to agree on code whose instrumentation can go
// wrong: evaluation order, generics, untyped constants, named types, panics.
func TestTargetedProfileMatchesSourceEdits(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/tricky\n\ngo 1.26.0\n")
	fixture(t, dir, "tricky.go", trickySource)
	fixture(t, dir, "tricky_test.go", trickyTests)
	probed, found := compareProfiles(t, dir, trickySource, func(line string) bool {
		// The type of a named bool, the constant 1/2, and on some processors
		// float arithmetic rule out a probe. Everything else shares one binary.
		return strings.HasPrefix(line, "func Named") || strings.HasPrefix(line, "func Untyped") || strings.HasPrefix(line, "func Generic")
	})
	if probed.Builds != 1 || probed.Incomplete != 0 {
		t.Errorf("%d builds, %d incomplete", probed.Builds, probed.Incomplete)
	}
	for _, rule := range broadRules() {
		if found[rule] == 0 {
			t.Errorf("no mutant of %s", rule)
		}
	}
}

func broadRules() (rules []string) {
	for _, rule := range ruleCatalogue {
		if rule.targeted && !slices.Contains(comparisonRules, rule.name) {
			rules = append(rules, rule.name)
		}
	}
	return rules
}

// compareProfiles runs the default profile and the source edits on the one file
// of dir, and reports mutants on which they disagree. mayReplay names the lines
// whose mutants may have no probe. found counts the mutants of each rule.
func compareProfiles(t *testing.T, dir, code string, mayReplay func(line string) bool) (probed Report, found map[string]int) {
	t.Helper()
	run := func(sourceOnly bool) Report {
		t.Helper()
		report, err := Run(t.Context(), Config{Dir: dir, Jobs: 4, SourceOnly: sourceOnly, Rules: broadRules(), KilledFindings: true, ShowUnreached: true})
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	probed = run(false)
	native := run(true)
	source := strings.Split(code, "\n")
	verdicts := make(map[string]Finding)
	killed := make(map[int]Finding)
	for _, f := range native.Findings {
		verdicts[f.ID] = f
		if f.Status == "killed" {
			killed[f.Line] = f
		}
	}
	found = make(map[string]int)
	for _, f := range probed.Findings {
		line := source[f.Line-1]
		if f.Status == "unreached" {
			if kill, ok := killed[f.Line]; ok {
				t.Errorf("unreached %q, but the tests kill %s %q -> %q in %s", f.Expression, kill.Rule, kill.Expression, kill.Mutation, line)
			}
			continue
		}
		found[f.Rule]++
		if f.Evidence == "source-replay" && !mayReplay(line) {
			t.Errorf("source replay of %s %q in %s", f.Rule, f.Expression, line)
		}
		// A source edit that leaves a variable or an import unused is repaired.
		if want, ok := verdicts[f.ID]; !ok || want.Status != f.Status {
			t.Errorf("%s:%d %s %q -> %q: probe %s (%s), source %q %s", f.File, f.Line, f.Rule, f.Expression, f.Mutation, f.Status, f.Evidence, want.Status, want.Detail)
		}
	}
	return probed, found
}

// Each function has a mutant whose effect a probe can misjudge: the value looks
// the same, is read too early, or is evaluated too often.
func TestTargetedProfileSeesSubtleEffects(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/subtle\n\ngo 1.26.0\n")
	fixture(t, dir, "subtle.go", subtleSource)
	fixture(t, dir, "subtle_test.go", subtleTests)
	report, _ := compareProfiles(t, dir, subtleSource, func(line string) bool {
		return strings.HasPrefix(line, "func Float") || strings.HasPrefix(line, "func Less") ||
			strings.Contains(line, "for range [1]bool{") || strings.HasSuffix(line, "// replay")
	})
	if report.Incomplete != 0 || report.Unreached != 0 {
		t.Errorf("%d incomplete, %d unreached", report.Incomplete, report.Unreached)
	}
	source := strings.Split(subtleSource, "\n")
	want := make(map[string]string)
	for i, line := range source {
		_, comment, _ := strings.Cut(line, " // ")
		if rule, status, ok := strings.Cut(comment, " "); ok {
			want[fmt.Sprintf("%d %s", i+1, rule)] = status
		}
	}
	for _, f := range report.Findings {
		key := fmt.Sprintf("%d %s", f.Line, f.Rule)
		if status, ok := want[key]; ok && status != f.Status {
			t.Errorf("%s %q -> %q is %s, want %s: %s", f.Rule, f.Expression, f.Mutation, f.Status, status, source[f.Line-1])
		}
		delete(want, key)
	}
	for key, status := range want {
		t.Errorf("line and rule %s: no mutant, want one that is %s", key, status)
	}
}

// The comments give the verdict on the mutants of a rule.
const subtleSource = `package subtle

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
)

type Fault struct{}

func (*Fault) Error() string { return "fault" }

type Meters float32

type Step uint8

const First Step = 1

func Typed(p *Fault) error { return p } // return-nil killed

func Pointer(p *Fault) *Fault { return p } // return-nil source-survivor

var last error

func compute() int {
	last = errors.New("late")
	return 1
}

func Late() (int, error) { return compute(), last } // return-nil killed

func Captured() (int, error) {
	var err error
	set := func() int {
		err = errors.New("late")
		return 1
	}
	return set(), err // return-nil killed
}

func Less[T cmp.Ordered](a, b T) bool { return a < b } // source-operator source-survivor

func Lowest(a, b float64) float64 { return min(a, b) } // min-max killed

func Shortest(a, b Meters) Meters { return min(a, b) } // min-max killed

func Highest(a, b float64) float64 { return math.Max(a, b) } // min-max killed

func Bottom(xs []float64) float64 { return slices.Min(xs) } // min-max killed

func FloatDifference(a, b float64) float64 { return a - b } // source-operator killed

func FloatSubtract(a, b float64) float64 { a -= b; return a } // source-operator killed

func FloatFused(a, b float64) float64 { return a/b - 1 } // source-operator killed

func Zero(n int) int { return 0 * n } // source-operator killed

func Size(xs []int) int {
	const n = len([1]int{xs[0]})
	return n
}

func Width(xs []int) int { return len([1]int{xs[0]}) }

func Tail(xs []int) []int { return xs[First:] } // sequence-end killed

func Rest(xs []int) []int { return xs[uint(1):] } // sequence-end killed

func Factory(xs []int, calls *int) {
	sort.Slice(xs, counted(xs, calls)) // sort-order source-survivor
}

func counted(xs []int, calls *int) func(i, j int) bool {
	*calls += 1
	return func(i, j int) bool { return xs[i] < xs[j] }
}

type Holder struct{ list *[]int }

func (h *Holder) compare(a, b int) int {
	h.list = nil
	return cmp.Compare(a, b)
}

func (h *Holder) Sort() {
	slices.SortFunc(*h.list, h.compare) // sort-order killed
}

func FloatPlusZero(a float64) float64 { return a + 0 } // source-operator killed

func FloatMinusZero(a float64) float64 { a -= 0; return a } // source-operator killed

func Parenthesized(p *Fault) *Fault { return(p) } // return-nil killed

func SortFloats(xs []float64) { sort.Float64s(xs) } // sort-order killed

func SortZeros(xs []float64) { sort.Float64s(xs) } // sort-order source-survivor

func SortNothing() { sort.Ints(nil); sort.Strings(nil); sort.Float64s(nil) }

func Deferred(xs []int) {
	less := func(i, j int) bool { return xs[i] < xs[j] }
	defer sort.Slice(xs, less) // sort-order killed
	less = func(i, j int) bool { return xs[i] > xs[j] }
}

var ranks = []int{2, 1}

func tmtI(i, j int) bool { return ranks[i] < ranks[j] }

func SortRanks() { sort.Slice(ranks, tmtI) } // sort-order killed

func ReplayRange(xs []bool) (n int) {
	for range [1]bool{true && xs[0]} { // source-operator source-survivor
		n++
	}
	return n
}

func ReplayCorner(xs [][][]int) (n int) {
	defer func() { recover() }()
	n = xs[0][0][0] // replay
	return n
}

func SortCorner(xs [][][]int) (done bool) {
	defer func() { recover() }()
	sort.Ints(xs[0][0]) // replay
	return true
}

func TailMessage(xs []int) (text string) {
	defer func() { text = fmt.Sprint(recover()) }()
	_ = xs[1:] // sequence-end killed
	return ""
}

func InitMessage(xs []int) (text string) {
	defer func() { text = fmt.Sprint(recover()) }()
	_ = xs[:len(xs)-1] // sequence-end killed
	return ""
}
`

const subtleTests = `package subtle

import (
	"math"
	"slices"
	"testing"
)

func Test(t *testing.T) {
	check := func(name string, ok bool) {
		t.Helper()
		if !ok {
			t.Error(name)
		}
	}
	negative := math.Copysign(0, -1)
	check("typed", Typed(nil) != nil)
	Pointer(nil)
	_, err := Late()
	check("late", err != nil)
	_, err = Captured()
	check("captured", err != nil)
	check("less", !Less(math.NaN(), 1))
	check("lowest", math.Signbit(Lowest(0, negative)))
	check("shortest", math.Signbit(float64(Shortest(0, Meters(negative)))))
	check("highest", !math.Signbit(Highest(0, negative)))
	check("bottom", math.Signbit(Bottom([]float64{0, negative})))
	check("difference", math.Signbit(FloatDifference(negative, 0)))
	check("subtract", math.Signbit(FloatSubtract(negative, 0)))
	check("fused", FloatFused(3, 2) == 0.5)
	check("zero", Zero(0) == 0)
	check("size", Size(nil) == 1 && Width(nil) == 1)
	check("tail", Tail([]int{1, 2})[0] == 2)
	check("rest", Rest([]int{1, 2})[0] == 2)
	for _, xs := range [][]int{nil, {1}, {3, 1, 2}} {
		calls := 0
		Factory(xs, &calls)
		check("factory", calls == 1)
	}
	xs := []int{2, 1}
	(&Holder{&xs}).Sort()
	check("sort", slices.Equal(xs, []int{1, 2}))
	check("plus zero", !math.Signbit(FloatPlusZero(negative)))
	check("minus zero", math.Signbit(FloatMinusZero(negative)))
	check("parenthesized", Parenthesized(&Fault{}) != nil)
	floats := []float64{2, 1}
	SortFloats(floats)
	check("floats", floats[0] == 1)
	zeros := []float64{negative, 0}
	SortZeros(zeros)
	check("zeros", math.Signbit(zeros[0]) && !math.Signbit(zeros[1]))
	SortNothing()
	xs = []int{2, 1}
	Deferred(xs)
	check("deferred", slices.Equal(xs, []int{1, 2}))
	SortRanks()
	check("ranks", slices.Equal(ranks, []int{1, 2}))
	check("range", ReplayRange(nil) == 1)
	check("corner", ReplayCorner([][][]int{{}, {{1}}}) == 0)
	check("sort corner", SortCorner([][][]int{{{1}}}) && !SortCorner([][][]int{{}, {{1}}}))
	check("tail message", TailMessage(nil) == "runtime error: slice bounds out of range [1:0]")
	check("init message", InitMessage(nil) == "runtime error: slice bounds out of range [:-1]")
}
`

// A binary that the tests build has no probes, so its code looks unreached.
func TestTargetedProfileRunsCodeOfChildProcesses(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	const code = "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"strconv\"\n)\n\nfunc Double(x int) int { return x * 2 }\n\nfunc Loud(s string) bool { return s == \"loud\" }\n\nfunc main() {\n\tx, _ := strconv.Atoi(os.Args[1])\n\tfmt.Print(Double(x), Loud(os.Args[2]))\n}\n"
	fixture(t, dir, "go.mod", "module example.org/child\n\ngo 1.26.0\n")
	fixture(t, dir, "main.go", code)
	fixture(t, dir, "main_test.go", `package main

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestChild(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "child.exe")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := exec.Command(bin, "3", "loud").Output(); err != nil || string(out) != "6 true" {
		t.Fatalf("%v %s", err, out)
	}
}
`)
	run := func(cfg Config) Report {
		t.Helper()
		cfg.Dir, cfg.Jobs, cfg.KilledFindings, cfg.ShowUnreached = dir, 4, true, true
		cfg.Rules = []string{"source-operator:arithmetic", "source-operator:comparison"}
		report, err := Run(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	verdicts := func(report Report) map[string]string {
		found := make(map[string]string)
		for _, f := range report.Findings {
			found[f.ID] = f.Status
		}
		return found
	}
	targeted := run(Config{})
	full, native := verdicts(run(Config{Full: true})), verdicts(run(Config{SourceOnly: true}))
	if targeted.Killed != 2 || targeted.Unreached != 0 || targeted.Sites != 2 || targeted.Incomplete != 0 {
		t.Errorf("%+v", targeted)
	}
	for id, status := range verdicts(targeted) {
		if full[id] != status || native[id] != status {
			t.Errorf("%s: targeted %s, full %s, source %s", id, status, full[id], native[id])
		}
	}
}

func TestEnvironmentReadsPersistentGOAMD64(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "goenv", "GOAMD64=v3\n")
	t.Setenv("GOENV", filepath.Join(dir, "goenv"))
	t.Setenv("GOAMD64", "")
	env, err := environment(t.Context(), dir)
	if err != nil || env.GOAMD64 != "v3" {
		t.Errorf("GOAMD64 %q, %v", env.GOAMD64, err)
	}
}

const trickySource = `package tricky

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
)

type Flag bool

type Code string

func (c Code) Error() string { return string(c) }

const ErrCode Code = "code"

type Number interface{ ~int | ~float64 }

type Node struct {
	Next *Node
	Rank int
}

var trace []string

func note(name string, value int) int {
	trace = append(trace, name)
	return value
}

func Named(a, b Flag) Flag { return a && !b }

func Generic[T Number](a, b T) T { return a*b - 1 }

func Largest[T cmp.Ordered](a, b T) T { return max(a, b) }

func Untyped(a float64) float64 { return a + 1/2 }

func Text(a, b string) string { return a + "+" + b }

func Guarded(n *Node) bool { return n != nil && n.Next != nil && n.Next.Rank > 1 }

func Order(a int) int { return note("x", a) + note("y", 2)*note("z", 3) }

func Switch(a, b bool) string {
	switch {
	case a && b:
		return "both"
	case a || b:
		return "one"
	}
	return "none"
}

func Coded(fail bool) error {
	if fail {
		return ErrCode
	}
	return nil
}

func Rank(n *Node) (int, bool) {
	if n == nil {
		return 0, false
	}
	return n.Rank, true
}

func Two(n *Node) (next *Node, err error) {
	if n == nil {
		return nil, errors.New("nil node")
	}
	return n.Next, nil
}

func Recovers(xs []int) (out int) {
	defer func() {
		if r := recover(); r != nil {
			out = -1
		}
	}()
	return xs[0] + len(xs)
}

func Labels(grid [][]int) int {
	sum := 0
outer:
	for _, row := range grid {
		for _, x := range row {
			if x == 0 {
				continue outer
			}
			if x < 0 {
				break outer
			}
			sum += x
		}
	}
	return sum
}

func Closure(xs []int) int {
	add := func(total, x int) int { return total + x }
	total := 0
	for _, x := range xs {
		total = add(total, x)
	}
	return total
}

func Ends(xs []int, s string) (int, string) {
	last := xs[len(xs)-1]
	return last, s[1:]
}

func Bytes(a, b uint8) uint8 { return a - b }

func Divide(a, b int) int { return a * b }

func Extremes(a, b float64) float64 { return math.Min(a, b) }

type byRank []Node

func (r byRank) Len() int           { return len(r) }
func (r byRank) Less(i, j int) bool { return r[i].Rank < r[j].Rank }
func (r byRank) Swap(i, j int)      { r[i], r[j] = r[j], r[i] }

func Sorted(nodes []Node, names []string) {
	sort.Sort(byRank(nodes))
	slices.SortFunc(names, strings.Compare)
}

func Shadow(len int, xs []int) int {
	min := func(a, b int) int { return a }
	return min(len, 2) + xs[0]
}

func Receive(ch chan bool, stop bool) int {
	select {
	case ok := <-ch:
		if !ok || stop {
			return 0
		}
	default:
		return 2
	}
	return 1
}

func Check(valid bool) {
	if !valid {
		panic("invalid")
	}
}

func Never(a, b bool) bool { return a || b }
`

const trickyTests = `package tricky

import (
	"slices"
	"testing"
)

func panics(f func()) (did bool) {
	defer func() { did = recover() != nil }()
	f()
	return false
}

func Test(t *testing.T) {
	check := func(ok bool) {
		t.Helper()
		if !ok {
			t.Error("wrong")
		}
	}
	check(bool(Named(true, false) && !Named(true, true)))
	check(Generic(2, 3) == 5 && Generic(0.5, 4.0) == 1)
	check(Largest("a", "b") == "b")
	check(Untyped(1) == 1)
	check(Text("a", "b") == "a+b")
	check(!Guarded(nil) && !Guarded(&Node{}) && Guarded(&Node{Next: &Node{Rank: 5}}))
	check(Order(1) == 7 && slices.Equal(trace, []string{"x", "y", "z"}))
	check(Switch(true, true) == "both" && Switch(true, false) == "one")
	check(Coded(true) == ErrCode && Coded(false) == nil)
	if next, err := Two(&Node{Next: &Node{Rank: 1}}); err != nil || next == nil {
		t.Error("two")
	}
	Two(nil)
	_, ok := Rank(nil)
	check(!ok)
	Rank(&Node{})
	check(Recovers(nil) == -1 && Recovers([]int{4, 5}) == 6)
	check(Labels([][]int{{1, 0, 5}, {2, -1, 7}, {9}}) == 3)
	Closure([]int{1, 2})
	last, rest := Ends([]int{1, 2}, "ab")
	check(last == 2 && rest == "b")
	Bytes(1, 2)
	check(Divide(3, 1) == 3)
	check(panics(func() { Check(false) }))
	check(Extremes(1, 2) == 1)
	nodes, names := []Node{{Rank: 2}, {Rank: 1}}, []string{"b", "a"}
	Sorted(nodes, names)
	check(nodes[0].Rank == 1)
	check(Shadow(1, []int{5}) == 6)
	ch := make(chan bool, 1)
	check(Receive(ch, false) == 2)
	ch <- true
	check(Receive(ch, false) == 1)
}
`

// Selecting the comparisons gives the profile of earlier versions, without the
// probes of the other rules.
func TestRuleSelection(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/rules\n\ngo 1.26.0\n")
	fixture(t, dir, "rules.go", "package rules\n\nfunc In(x int, on bool) int {\n\tif on && x > 3 {\n\t\treturn x + 1\n\t}\n\treturn x\n}\n")
	fixture(t, dir, "rules_test.go", "package rules\n\nimport \"testing\"\n\nfunc TestIn(t *testing.T) {\n\tif In(9, true) != 10 {\n\t\tt.Fatal(\"in\")\n\t}\n}\n")
	list := func(cfg Config) (rules []string, sites int) {
		t.Helper()
		cfg.Dir, cfg.List = dir, true
		report, err := Run(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range report.Findings {
			rule := f.Rule
			if f.RuleCategory != "" {
				rule += ":" + f.RuleCategory
			}
			if !slices.Contains(rules, rule) {
				rules = append(rules, rule)
			}
		}
		slices.Sort(rules)
		return rules, report.Sites
	}
	for name, tc := range map[string]struct {
		cfg   Config
		want  []string
		sites int
	}{
		"default":         {Config{}, []string{"boolean-operand", "boundary", "guard-outcome", "negation", "source-operator:arithmetic", "source-operator:logical", "threshold"}, 4},
		"comparisons":     {Config{Rules: comparisonRules}, []string{"boundary", "negation", "threshold"}, 1},
		"boundary option": {Config{Comparison: "boundary"}, []string{"boundary"}, 1},
		"conventional":    {Config{Conventional: true}, []string{"boundary", "negation"}, 1},
		"one category":    {Config{Rules: []string{"source-operator:logical"}}, []string{"source-operator:logical"}, 1},
		"two categories":  {Config{Rules: []string{"source-operator:logical", "source-operator:arithmetic"}}, []string{"source-operator:arithmetic", "source-operator:logical"}, 2},
		"excluded":        {Config{ExcludeRules: []string{"source-operator", "boolean-operand", "margin"}}, []string{"boundary", "guard-outcome", "negation", "threshold"}, 2},
		"both filters":    {Config{Rules: []string{"source-operator", "boundary"}, ExcludeRules: []string{"source-operator:logical"}}, []string{"boundary", "source-operator:arithmetic"}, 2},
	} {
		if rules, sites := list(tc.cfg); !slices.Equal(rules, tc.want) || sites != tc.sites {
			t.Errorf("%s: rules %q on %d sites, want %q on %d", name, rules, sites, tc.want, tc.sites)
		}
	}
	report, err := Run(t.Context(), Config{Dir: dir, Jobs: 1, Rules: comparisonRules})
	if err != nil {
		t.Fatal(err)
	}
	if report.SourceRuns != 0 || report.Sites != 1 || report.Survived == 0 || slices.ContainsFunc(report.Findings, func(f Finding) bool { return !slices.Contains(comparisonRules, f.Rule) }) {
		t.Errorf("comparisons only: %+v", report)
	}
}

func allCategories(name string) (selected []string) {
	rule, _ := ruleNamed(name)
	for _, category := range rule.categories {
		selected = append(selected, name+":"+category)
	}
	return selected
}

func TestValidateSelectedRules(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		want string // part of the error; empty if valid
	}{
		{Config{Rules: []string{"min-max", "source-operator:logical", "boundary"}}, ""},
		{Config{Rules: []string{"min-mx"}}, `did you mean "min-max"?`},
		{Config{Rules: []string{""}}, "must not be empty"},
		{Config{Rules: []string{"source-operator:logic"}}, "supported: arithmetic, bitwise, comparison, logical"},
		{Config{Rules: []string{"min-max:x"}}, "does not support categories"},
		{Config{Rules: []string{"string-literal"}}, "needs --full or --source-only"},
		{Config{Rules: []string{"source-operator:bitwise"}}, "needs --full or --source-only"},
		{Config{Rules: []string{"string-literal"}, Full: true}, ""},
		{Config{Rules: []string{"min-max"}, Conventional: true}, "--conventional"},
		{Config{Rules: []string{"min-max"}, Conventional: true, Full: true}, ""},
		{Config{Rules: []string{"margin"}, Conventional: true}, "--conventional"},
		{Config{Rules: []string{"negation"}, Conventional: true}, ""},
		{Config{Rules: []string{"min-max"}, Comparison: "boundary"}, "--comparison boundary"},
		{Config{Rules: []string{"negation"}, Comparison: "boundary"}, "--comparison boundary"},
		{Config{Rules: []string{"boundary"}, Comparison: "boundary"}, ""},
		{Config{Rules: []string{"boundary"}, SourceOnly: true}, "source-operator:comparison"},
		{Config{Rules: []string{"revert"}}, "--undo-changes"},
		{Config{Rules: []string{"revert"}, UndoChanges: true}, ""},
		{Config{Rules: []string{"weakened-test"}}, "select those"},
		{Config{Rules: []string{"negation"}, ExcludeRules: []string{"negation"}}, "leaves nothing"},
		{Config{Rules: []string{"negation", "min-max"}, ExcludeRules: []string{"negation"}}, ""},
		{Config{Rules: []string{"source-operator:logical"}, ExcludeRules: []string{"source-operator:logical"}}, "leaves nothing"},
		{Config{Rules: []string{"source-operator:logical"}, ExcludeRules: []string{"source-operator"}}, "leaves nothing"},
		{Config{Rules: []string{"source-operator"}, ExcludeRules: []string{"source-operator:logical"}}, ""},
		{Config{Rules: []string{"source-operator"}, ExcludeRules: []string{"source-operator:logical", "source-operator:arithmetic", "source-operator:comparison"}}, "leaves nothing"},
		{Config{Rules: []string{"string-literal"}, ExcludeRules: []string{"string-literal:messages"}, Full: true}, ""},
		{Config{Rules: []string{"statement-remove"}}, ""},
		// With --full, source-operator also swaps break and continue, which have no category.
		{Config{Rules: []string{"operator-grouping"}, ExcludeRules: allCategories("operator-grouping"), Full: true}, "leaves nothing"},
		{Config{Rules: []string{"operator-grouping"}, ExcludeRules: allCategories("operator-grouping"), SourceOnly: true}, "leaves nothing"},
		{Config{Rules: []string{"operator-grouping"}, ExcludeRules: allCategories("operator-grouping")[1:], Full: true}, ""},
		{Config{Rules: []string{"operator-grouping"}, ExcludeRules: []string{"operator-grouping:arithmetic", "operator-grouping:comparison", "operator-grouping:logical"}, Full: true}, ""},
		{Config{Rules: []string{"source-operator"}, ExcludeRules: allCategories("source-operator"), Full: true}, ""},
	} {
		err := validateSelectedRules(tc.cfg)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%+v: got %v, want %q", tc.cfg.Rules, err, tc.want)
		}
	}
}

// RULE:CATEGORY selects the mutants of that category, not those without one.
func TestCategorySelection(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/category\n\ngo 1.26.0\n")
	fixture(t, dir, "category.go", "package category\n\nimport \"errors\"\n\nvar Name = \"name\"\n\nvar Err = errors.New(\"failed\")\n\nfunc Sum(xs []int) (sum int) {\n\tfor i := 0; i < len(xs); i++ {\n\t\tif xs[i] == 9 {\n\t\t\tbreak\n\t\t}\n\t\tsum += -xs[i]\n\t}\n\treturn ^sum\n}\n")
	for selected, want := range map[string][]string{
		"string-literal:messages":    {`"failed"`},
		"string-literal":             {`"failed"`, `"name"`},
		"source-operator:arithmetic": {"++", "+=", "+=", "+=", "+=", "-"},
		"source-operator:bitwise":    {"^"},
	} {
		report, err := Run(t.Context(), Config{Dir: dir, List: true, SourceOnly: true, Rules: []string{selected}})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range report.Findings {
			got = append(got, f.Expression)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("--rule %s: %q, want %q", selected, got, want)
		}
	}
}

func TestProfileCoversRule(t *testing.T) {
	for rule, want := range map[string]bool{"boundary": true, "min-max": true, "guard-outcome": true, "statement-remove": false, "source-operator": false, "return-nil": false, "string-literal": false, "": false} {
		if got := ProfileCoversRule(rule); got != want {
			t.Errorf("%q: %t", rule, got)
		}
	}
}

// Unreached code costs no run, not even the compilation of an edit without a
// probe, and a package without tests is unreached as a whole.
func TestTargetedProfileSkipsUnreachedCode(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/unreached\n\ngo 1.26.0\n")
	fixture(t, dir, "a/a.go", "package a\n\nfunc Used(x bool) bool { return !x }\n\nfunc Unused(x, y int) int { return min(x, y) + 2*3 }\n")
	fixture(t, dir, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestUsed(t *testing.T) {\n\tif Used(true) {\n\t\tt.Fatal(\"used\")\n\t}\n}\n")
	fixture(t, dir, "b/b.go", "package b\n\nconst Size = 4 * 8\n\nfunc Both(x, y bool) bool { return x && y }\n")
	var warn bytes.Buffer
	report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"./..."}, Jobs: 2, ShowUnreached: true, KilledFindings: true, Warn: &warn})
	if err != nil {
		t.Fatal(err)
	}
	unreached := 0
	for _, f := range report.Findings {
		if f.Status == "unreached" {
			unreached++
		}
	}
	// !x is killed; min, + and 2*3 are unreached, and so are 4*8 and x && y.
	if report.SourceRuns != 0 || report.Replays != 1 || report.Killed != 1 || report.Unreached != 5 || unreached != 5 || report.Sites != 6 || report.Survived != 0 || report.Incomplete != 0 {
		t.Errorf("%+v", report)
	}
	if got := warn.String(); !strings.Contains(got, "1 probe replay(s)") || strings.Contains(got, "source mutation") {
		t.Errorf("the estimate counts mutants that need no run: %s", got)
	}
}

// Previous tests still have to reach mutants that the current tests no longer do.
func TestTargetedProfileFindsWeakenedTests(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/weak\n\ngo 1.26.0\n")
	fixture(t, dir, "weak.go", "package weak\n\nfunc Both(x, y bool) bool { return x && y }\n\nfunc Other() {}\n")
	fixture(t, dir, "weak_test.go", "package weak\n\nimport \"testing\"\n\nfunc TestBoth(t *testing.T) {\n\tif !Both(true, true) || Both(true, false) || Both(false, true) {\n\t\tt.Fatal(\"both\")\n\t}\n}\n")
	gitExec(t, dir, "init", "-q")
	gitExec(t, dir, "add", ".")
	gitExec(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "--no-gpg-sign", "-m", "initial")
	fixture(t, dir, "weak_test.go", "package weak\n\nimport \"testing\"\n\nfunc TestOther(t *testing.T) { Other() }\n")
	report, err := Run(t.Context(), Config{Dir: dir, Since: "HEAD", Jobs: 2, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var rules []string
	for _, f := range report.Findings {
		if f.Status == "weakened-test" {
			rules = append(rules, f.Rule)
		}
	}
	slices.Sort(rules)
	if want := []string{"boolean-operand", "boolean-operand", "source-operator"}; !slices.Equal(rules, want) {
		t.Errorf("weakened rules %q, want %q: %+v", rules, want, report)
	}
}

// Without a current test, the comparison with the previous tests must keep the
// unreached edits that have no probe, like those of a run without --since.
func TestTargetedProfileKeepsUnreachedWithoutCurrentTests(t *testing.T) {
	skipSlowInShort(t)
	t.Parallel()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/gone\n\ngo 1.26.0\n")
	fixture(t, dir, "gone.go", "package gone\n\nfunc Same(x bool) bool { return !x }\n\nfunc Not(x bool) bool { return x }\n")
	fixture(t, dir, "gone_test.go", "package gone\n\nimport \"testing\"\n\nfunc TestNot(t *testing.T) { Not(true) }\n")
	gitExec(t, dir, "init", "-q")
	gitExec(t, dir, "add", ".")
	gitExec(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "--no-gpg-sign", "-m", "initial")
	fixture(t, dir, "gone.go", "package gone\n\nfunc Same(x bool) bool { return !x }\n\nconst Size = 4 * 8\n\nfunc Not(x bool) bool { return !x }\n")
	fixture(t, dir, "gone_test.go", "package gone\n")
	// Same is unchanged, so without it there would be nothing to compare.
	for since, want := range map[string][]string{"": {"!x", "!x", "*"}, "HEAD": {"!x", "*"}} {
		report, err := Run(t.Context(), Config{Dir: dir, Since: since, Jobs: 2, ShowUnreached: true, Timeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		var unreached []string
		for _, f := range report.Findings {
			if f.Status == "unreached" {
				unreached = append(unreached, f.Expression)
			}
		}
		slices.Sort(unreached)
		if !slices.Equal(unreached, want) || report.Unreached != len(want) || report.Sites != len(want) || since != "" && report.PreviousRuns == 0 {
			t.Errorf("since %q: unreached %q (%d) of %d sites, want %q", since, unreached, report.Unreached, report.Sites, want)
		}
	}
}

// Removing a panic was statement-remove of --full before the default profile
// had it. Baselines and ignore comments hold that rule and this ID.
func TestPanicRemovalKeepsItsID(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/panics\n\ngo 1.26.0\n")
	fixture(t, dir, "panics.go", "package panics\n\nfunc Check(invalid bool) {\n\tif invalid {\n\t\tpanic(\"invalid\")\n\t}\n}\n")
	const id = "8507dde89dcc786b9cd4c08472c888be"
	for name, cfg := range map[string]Config{"default": {}, "full": {Full: true}, "source-only": {SourceOnly: true}} {
		cfg.Dir, cfg.List, cfg.Rules = dir, true, []string{"statement-remove"}
		report, err := Run(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Findings) != 1 || report.Findings[0].ID != id {
			t.Errorf("%s: %+v, want one finding with ID %s", name, report.Findings, id)
		}
	}
}
