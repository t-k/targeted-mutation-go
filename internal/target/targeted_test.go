package target

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type foundEdit struct {
	line                int
	kind, before, after string
	probed              bool
}

func discoverEdits(t *testing.T, dir string, options Discovery) []foundEdit {
	t.Helper()
	packages, err := Discover(context.Background(), dir, []string{"."}, "", nil, options)
	if err != nil {
		t.Fatal(err)
	}
	var found []foundEdit
	for _, pkg := range packages {
		for _, file := range pkg.Files {
			for i := range file.Edits {
				e := &file.Edits[i]
				found = append(found, foundEdit{e.Line, e.Kind, e.Before, e.After, e.Site != nil})
			}
		}
	}
	return found
}

// buildInstrumented compiles the package with its probes.
func buildInstrumented(t *testing.T, dir string, options Discovery) {
	t.Helper()
	packages, err := Discover(context.Background(), dir, []string{"."}, "", nil, options)
	if err != nil {
		t.Fatal(err)
	}
	scratch, overlay, sites := t.TempDir(), make(map[string]string), 0
	replace := func(r Replacement) {
		name := fmt.Sprintf("%d.go", len(overlay))
		write(t, scratch, name, string(r.Data))
		overlay[r.Path] = filepath.Join(scratch, name)
	}
	for _, pkg := range packages {
		for _, file := range pkg.Files {
			for _, site := range file.Sites {
				site.ID = sites
				sites++
			}
			replace(Replacement{Path: file.Path, Data: Rewrite(file, pkg.Prefix)})
		}
		for _, r := range Runtime(pkg) {
			replace(r)
		}
	}
	data, err := json.Marshal(map[string]any{"Replace": overlay})
	if err != nil {
		t.Fatal(err)
	}
	write(t, scratch, "overlay.json", string(data))
	cmd := exec.Command("go", "build", "-gcflags=-e", "-overlay="+filepath.Join(scratch, "overlay.json"), "-o", os.DevNull, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil || sites == 0 {
		t.Errorf("instrumented package with %d sites: %v\n%s", sites, err, out)
	}
}

// The rows cover what the default profile takes, and what it leaves out because
// it would be equivalent, invalid, or noise. A trailing "source" marks edits
// without a probe.
func TestTargetedCatalogue(t *testing.T) {
	rows := []struct {
		code string
		want []string
	}{
		{"func _(a, b bool) bool { return a && b }", []string{"boolean-operand a>true", "boolean-operand b>true", "source-operator &&>||"}},
		{"func _(a, b, c bool) bool { return a && b && c }", []string{"boolean-operand a>true", "boolean-operand b>true", "boolean-operand c>true", "operator-grouping a && b>((a) || (b))", "source-operator &&>||"}},
		{"func _(a bool) bool { return a && f() == 1 }", []string{"boolean-operand a>true", "boolean-operand f() == 1>true", "source-operator &&>||", "source-operator ==>!="}},
		{"func _(a bool) bool { return !a }", []string{"remove-not !a>a"}},
		{"func _(a bool) { if a { println() } }", []string{"condition-negation a>!(a)"}},
		{"func _(a, b int) { if a < b { println() } }", nil}, // the comparison rules judge it
		{"func _(a, b int) int { return a + b }", []string{"source-operator +>-"}},
		{"func _(a, b int) int { return a % b }", []string{"source-operator %>*"}},
		{"func _(a, b int) int { return a / b }", []string{"source-operator />*"}},
		{"func _(a, b int) int { return a ^ b | a &^ b << 1 }", nil},
		{"func _(a, b string) string { return a + b }", nil},
		{"func _(a, b string) string { a += b; return a }", nil},
		{"func _(a int) int { return a + 0 }", nil},
		{"func _(a int) int { return a - 0 }", nil},
		{"func _(a float64) float64 { return a + 0 }", []string{"source-operator +>- float"}}, // -0 + 0 is 0, -0 - 0 is -0
		{"func _(a float32) float32 { return a - 0.0 }", []string{"source-operator ->+ float"}},
		{"func _(a float64) float64 { a += 0; a -= 0; return a }", []string{"source-operator +=>-= float", "source-operator -=>+= float"}},
		{"func _[T ~int | ~float64](a T) T { return a - 0 }", []string{"source-operator ->+ float"}},
		{"const _ = 1.5 + 0", nil},
		{"func _(a int) int { return a * 1 }", nil},
		{"func _(a int) int { return a / 1 }", nil},
		{"func _(a float64) float64 { return a * 1.0 }", nil},
		{"func _[T ~int | ~string](a, b T) T { return a + b }", nil},
		{"func _[T ~int | ~float64](a, b T) T { return a * b }", []string{"source-operator *>/ float"}},
		{"func _(a float64) float64 { a *= 2; return a }", []string{"source-operator *=>/= float"}},
		{"func _[T ~int | ~float64](a, b T) T { a *= b; return a }", []string{"source-operator *=>/= float"}},
		{"func _[T cmp.Ordered](a, b T) bool { return a < b }", []string{"source-operator <>>= source"}}, // NaN
		{"func _[T ~int | ~string](a, b T) bool { return a < b }", []string{"source-operator <>>="}},
		{"func _(a int) int { return 0 * a }", []string{"source-operator *>/"}}, // 0 / 0 panics
		{"func _(a int) int { return 0 / a }", []string{"source-operator />*"}},
		{"const _ = 0 * 8", nil},
		{"func _(xs []int) int { return len([1]int{xs[0]}) }", nil}, // does not evaluate xs[0]
		{"func _(xs []int) int { const n = cap([1]int{xs[0]}); return n }", nil},
		{"func _(xs []int) uintptr { return unsafe.Sizeof(xs[0]) }", nil},
		{"func _(a int) int { a += 2; a -= 0; a *= 1; return a }", []string{"source-operator +=>-="}},
		{"func _(n int) { for i := 0; i < n; i += 2 { println() } }", nil},
		{"func _(xs []int) []int { return make([]int, 0, len(xs)+1) }", nil},
		{"func _(xs []int) map[int]int { return make(map[int]int, len(xs)*2) }", nil},
		{"func _(xs []int) []int { return make([]int, len(xs)+1) }", []string{"source-operator +>-"}},
		{"const ( _ = iota + 1; _ )", nil},
		{"const _ = 4 * 8", []string{"source-operator *>/ source"}},
		{"var _ = []int{4 * 8, 9 - 1}", nil},
		{"var _ = struct{ n int }{4 * 8}", []string{"source-operator *>/ source"}},
		{"func _(err error) bool { return err != nil }", []string{"source-operator !=>=="}},
		{"func _(a, b string) bool { return a < b }", []string{"source-operator <><=", "source-operator <>>="}},
		{"func _(xs []int) bool { return cap(xs) == f() }", []string{"source-operator ==>!="}},
		{"func _() bool { return f() < 2 }", []string{"source-operator <>>="}},
		{"func _() bool { return true }", []string{"return-boolean true>false"}},
		{"func _() (int, bool) { return 1, false }", []string{"return-boolean false>true"}},
		{"func _(p *int) *int { return p }", []string{"return-nil p>nil"}},
		{"func _(p *int) *int { return(p) }", []string{"return-nil (p)>(nil)"}},
		{"func _(err error) (int, error) { return 1, err }", []string{"return-nil err>nil"}},
		{"func _() error { return code(1) }", []string{"return-nil code(1)>nil"}},
		{"func _() error { return failed }", []string{"return-nil failed>nil"}}, // not of a type that can be nil
		{"func _(m map[int]int) map[int]int { return m }", nil},
		{"func _[E error](e E) E { return e }", nil}, // nil is no value of E
		{"func _[E error](e E) error { return e }", []string{"return-nil e>nil"}},
		{"func _(p *int, nil int) *int { return p }", nil},
		{"func _(a, b int) int { return min(a, b) }", []string{"min-max min>max"}},
		{"func _(a, b float64) float64 { return math.Max(a, b) }", []string{"min-max Max>Min"}},
		{"func _(a, b int) int { max := f; _ = max; return min(a, b) }", nil},
		{"func _(xs []int) int { return slices.Max(xs) }", []string{"min-max Max>Min"}},
		{"func _(xs []int) int { return xs[0] }", []string{"sequence-end xs[0]>xs[len(xs)-1]"}},
		{"func _(xs [][][]int) int { return xs[0][0][0] }", []string{"sequence-end xs[0]>xs[len(xs)-1]", "sequence-end xs[0][0]>xs[0][len(xs[0])-1] source", "sequence-end xs[0][0][0]>xs[0][0][len(xs[0][0])-1] source"}},
		{"func _(xs [][]int) []int { return xs[0][1:] }", []string{"sequence-end xs[0]>xs[len(xs)-1]", "sequence-end xs[0][1:]>xs[0][:len(xs[0])-1] source"}},
		{"func _(xs [][]int, i int) int { return xs[i][0] }", []string{"sequence-end xs[i][0]>xs[i][len(xs[i])-1]"}},
		{"func _(xs [][]int, i int) int { return xs[i+1][0] }", []string{"sequence-end xs[i+1][0]>xs[i+1][len(xs[i+1])-1] source", "source-operator +>-"}},
		{"func _(xs []bool) { for range [1]bool{true && xs[0]} { println() } }", []string{"boolean-operand xs[0]>true source", "sequence-end xs[0]>xs[len(xs)-1] source", "source-operator &&>|| source"}},
		{"func _(xs []int) int { return xs[len(xs)-1] }", []string{"sequence-end xs[len(xs)-1]>xs[0]"}},
		{"func _(xs []int) []int { return xs[1:] }", []string{"sequence-end xs[1:]>xs[:len(xs)-1]"}},
		{"func _(xs []int) []int { return xs[uint(1):] }", []string{"sequence-end xs[uint(1):]>xs[:len(xs)-1]"}},
		{"func _(xs []int, int bool) []int { return xs[one:] }", []string{"sequence-end xs[one:]>xs[:len(xs)-1]"}},
		{"func _(xs []int) []int { return xs[1.0:] }", []string{"sequence-end xs[1.0:]>xs[:len(xs)-1]"}},
		{"func _(xs []int) int { return xs[len(xs)-2] }", []string{"source-operator ->+"}},
		{"func _(xs []int) int { return xs[cap(xs)-1] }", nil},
		{"func _(s string) string { return s[:len(s)-1] }", []string{"sequence-end s[:len(s)-1]>s[1:]"}},
		{"func _(xs [2]int) int { return xs[0] }", nil},
		{"func _(xs []int, len int) int { return xs[0] }", nil},
		{"func _(xs []int) int { return xs[1] }", nil},
		{"func _(m map[int]int) int { return m[0] }", nil},
		{"func _(xs []int) { sort.Ints(xs) }", []string{"sort-order sort.Ints(xs)>sort.Sort(sort.Reverse(sort.IntSlice(xs)))"}},
		{"func _(xs []float64) { sort.Float64s(xs) }", []string{"sort-order sort.Float64s(xs)>sort.Sort(sort.Reverse(sort.Float64Slice(xs)))"}},
		{"func _() { sort.Ints(nil); sort.Strings(nil); sort.Float64s((nil)) }", nil},
		{"func _() { sort.Ints([]int(nil)) }", []string{"sort-order sort.Ints([]int(nil))>sort.Sort(sort.Reverse(sort.IntSlice([]int(nil)))) source"}},
		{"func _(xs [][]int) { sort.Ints(xs[0]) }", []string{"sequence-end xs[0]>xs[len(xs)-1]", "sort-order sort.Ints(xs[0])>sort.Sort(sort.Reverse(sort.IntSlice(xs[0])))"}},
		{"func _(xs []int) { slices.Sort(xs) }", []string{"sort-order slices.Sort(xs)>slices.Sort(xs); slices.Reverse(xs)"}},
		{"func _(xs []int) { slices.SortFunc(xs, func(a, b int) int { return 0 }) }", []string{"sort-order a, b>b, a"}},
		{"func _(xs []int) { sort.Slice(xs, func(i, j int) bool { return i < j }) }", []string{"sort-order i, j>j, i"}},
		{"func _(xs []int) { sort.Slice(xs, less) }", []string{"sort-order less>func(tmtLess func(int, int) bool) func(int, int) bool { return func(tmtI, tmtJ int) bool { return tmtLess(tmtJ, tmtI) } }(less)"}},
		{"func _(xs []int) { sort.Slice(xs, tmtI) }", []string{"sort-order tmtI>func(tmtLess func(int, int) bool) func(int, int) bool { return func(tmtI, tmtJ int) bool { return tmtLess(tmtJ, tmtI) } }(tmtI)"}},
		{"func _(xs []int, by func(i, j int) bool) { sort.Slice(xs, by) }", []string{"sort-order by>func(tmtLess func(int, int) bool) func(int, int) bool { return func(tmtI, tmtJ int) bool { return tmtLess(tmtJ, tmtI) } }(by)"}},
		{"func _(xs []int) { sort.Slice(xs, order(xs)) }", []string{"sort-order order(xs)>func(tmtLess func(int, int) bool) func(int, int) bool { return func(tmtI, tmtJ int) bool { return tmtLess(tmtJ, tmtI) } }(order(xs))"}},
		{"func _(p *[]int) { slices.SortFunc(*p, cmp.Compare[int]) }", []string{"sort-order slices.SortFunc(*p, cmp.Compare[int])>slices.SortFunc(*p, cmp.Compare[int]); slices.Reverse(*p)"}},
		{"func _(xs sort.Interface) { sort.Stable(xs) }", []string{"sort-order xs>sort.Reverse(xs)"}},
		{"func _(xs sort.Interface) { sort.Sort(sort.Reverse(xs)) }", []string{"sort-order sort.Reverse(xs)>xs"}},
		{"func _(n int) int { if n > 1 { return 1 }; return 2 }", []string{"guard-outcome return 1>"}},
		{"func _(n int) { if n > 1 { return } }", nil},
		{"func _(n int) { if n > 1 { return }; println() }", []string{"guard-outcome return>"}},
		{"func _(n int) int { if n > 1 { return 1 } else { println() }; return 2 }", nil},
		{"func _(xs []int) { for _, x := range xs { if x > 1 { continue } } }", nil},
		{"func _(xs []int) { for _, x := range xs { if x > 1 { continue }; println() } }", []string{"guard-outcome continue>"}},
		{"func _(xs []int) { for _, x := range xs { if x > 1 { break } } }", []string{"guard-outcome break>"}},
		{"func _(x int) { switch { default: if x > 1 { break } }; println() }", nil},
		{"func _(x int) { for { if x > 1 { break }; x++ } }", nil}, // would not end
		{"func _(x int) { if x > 1 { panic(1) }; println() }", []string{"statement-remove panic(1)>"}},
		{"//go:noinline\nfunc _(a bool) bool { return !a }", []string{"remove-not !a>a source"}},
	}
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/catalogue\n\ngo 1.26.0\n")
	var code strings.Builder
	code.WriteString("package catalogue\n\nimport (\n\t\"cmp\"\n\t\"math\"\n\t\"slices\"\n\t\"sort\"\n\t\"unsafe\"\n)\n\nvar _ = unsafe.Pointer(nil)\n\ntype step uint8\n\nconst one step = 1\n\nfunc less(i, j int) bool { return true }\n\nfunc order(xs []int) func(i, j int) bool { return less }\n\nfunc tmtI(i, j int) bool { return true }\n\nvar _ = cmp.Compare[int]\n\nvar _, _, _ = math.Pi, slices.Sort[[]int], sort.Ints\n\ntype code int\n\nfunc (code) Error() string { return \"\" }\n\nconst failed code = 2\n\nfunc f() int { return 1 }\n\n")
	want := make(map[string][]string)
	names := make(map[int]string)
	for _, row := range rows {
		first := strings.Count(code.String(), "\n") + 1
		code.WriteString(row.code + "\n")
		for line := first; line <= strings.Count(code.String(), "\n"); line++ {
			names[line] = row.code
		}
		want[row.code] = row.want
	}
	write(t, dir, "catalogue.go", code.String())
	got := make(map[string][]string)
	targeted := discoverEdits(t, dir, Discovery{Targeted: true})
	for _, e := range targeted {
		text := fmt.Sprintf("%s %s>%s", e.kind, e.before, e.after)
		if !e.probed {
			text += " source"
		}
		got[names[e.line]] = append(got[names[e.line]], text)
	}
	for _, row := range rows {
		slices.Sort(got[row.code])
		expected := slices.Clone(row.want)
		for i := range expected {
			mark := ""
			if fusesFloats(runtime.GOARCH, "") {
				mark = " source"
			}
			if text, float := strings.CutSuffix(expected[i], " float"); float {
				expected[i] = text + mark
			}
		}
		slices.Sort(expected)
		if !slices.Equal(got[row.code], expected) {
			t.Errorf("%s\n got %q\nwant %q", row.code, got[row.code], expected)
		}
	}
	// A mutant keeps its ID when the profile changes.
	for name, options := range map[string]Discovery{"full": {Full: true}, "source-only": {SourceOnly: true}} {
		full := make(map[foundEdit]bool)
		for _, e := range discoverEdits(t, dir, options) {
			e.probed = false
			full[e] = true
			if e.after == "%=" && strings.Contains(names[e.line], "~float64") {
				t.Errorf("%s: %%= of a float in %s", name, names[e.line])
			}
		}
		for _, e := range targeted {
			e.probed = false
			if !full[e] {
				t.Errorf("%s lacks %+v", name, e)
			}
		}
	}
	buildInstrumented(t, dir, Discovery{Targeted: true})
	buildInstrumented(t, dir, Discovery{Full: true})
	if edits := discoverEdits(t, dir, Discovery{}); len(edits) != 0 {
		t.Errorf("comparisons only: %+v", edits)
	}
}

// A replacement must not join with the word in front of it.
func TestReplacementsStayApart(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/apart\n\ngo 1.26.0\n")
	write(t, dir, "apart.go", "package apart\n\nfunc P(p *int) *int { return(p) }\n\nfunc N(n int) int { return(n) }\n\nfunc B(b bool) bool { return!b }\n\nfunc A(b bool) any { return(5) }\n")
	var got []string
	for _, e := range discoverEdits(t, dir, Discovery{Full: true}) {
		if strings.HasPrefix(e.kind, "return-") || e.kind == "remove-not" {
			got = append(got, e.kind+" "+e.after)
		}
	}
	want := []string{"return-nil (nil)", "return-zero (0)", "return-boolean (true)", "return-boolean (false)", "remove-not (b)", "return-zero (0)", "return-nil (nil)"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestProbesFollowLanguageVersion(t *testing.T) {
	const code = "package old\n\nimport \"math\"\n\nfunc Low(a, b float64) float64 { return math.Min(a, b) }\n\nfunc Not(a bool) bool { return !a }\n"
	for version, want := range map[string]int{"1.17": 0, "1.18": 2, "1.26.0": 2} {
		dir := t.TempDir()
		write(t, dir, "go.mod", "module example.org/old\n\ngo "+version+"\n")
		write(t, dir, "old.go", code)
		edits := discoverEdits(t, dir, Discovery{Targeted: true})
		if len(edits) != want || slices.ContainsFunc(edits, func(e foundEdit) bool { return !e.probed }) {
			t.Errorf("go %s: %+v", version, edits)
		}
	}
}

// Zeros of different sign are equal, but 1/x and math.Signbit tell them apart.
func TestNumberProbeSeesSignOfZero(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/probes\n\ngo 1.18\n")
	pkg := Package{Name: "probes", Prefix: "tmt", Dir: dir, Files: []*File{{Sites: []*Site{{Arith: true, Number: true}}}}}
	for _, r := range Runtime(pkg) {
		write(t, dir, filepath.Base(r.Path), string(r.Data))
	}
	write(t, dir, "probes_test.go", `package probes

import (
	"math"
	"testing"
)

type meters float32

func Test(t *testing.T) {
	negative := math.Copysign(0, -1)
	for name, ok := range map[string]bool{
		"-0 + 0 and -0 - 0": tmtNumberDiffers(1, 2, negative, 0.0),
		"named float32":     tmtNumberDiffers(1, 2, meters(negative), 0),
		"-1 * 0 and -1 / 0": tmtNumberDiffers(3, 4, -1.0, 0.0),
		"0 + 0 and 0 - 0":   !tmtNumberDiffers(1, 2, 0.0, 0.0),
		"NaN":               !tmtNumberDiffers(1, 2, math.NaN(), 1.0),
		"integers":          !tmtNumberDiffers(1, 2, 0, 0) && tmtNumberDiffers(1, 2, 0, 1),
		"division by zero":  tmtNumberDiffers(3, 4, 0, 0),
		"strings":           !tmtDiffers("ab"[:1], "a") && tmtDiffers("a", "b"),
	} {
		if !ok {
			t.Error(name)
		}
	}
}
`)
	cmd := exec.Command("go", "test", ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

// A fused multiply-add rounds once, so a probe between the two operations would
// change what the tests see.
func TestFusesFloats(t *testing.T) {
	for _, tc := range []struct {
		arch, level string
		want        bool
	}{{"arm64", "", true}, {"amd64", "", true}, {"amd64", "v1", false}, {"amd64", "v2", false}, {"amd64", "v3", true}, {"386", "", false}, {"s390x", "", true}} {
		if got := fusesFloats(tc.arch, tc.level); got != tc.want {
			t.Errorf("%s %q: %t", tc.arch, tc.level, got)
		}
	}
}
