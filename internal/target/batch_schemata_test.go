package target

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBatchSchemataPICT(t *testing.T) {
	data, err := os.ReadFile("../../verification/pict/perf-batch-schemata.tsv")
	if err != nil {
		t.Fatal(err)
	}
	funcs := map[string]string{
		"ordinary":  "func f() int {return 42}",
		"named":     "func f()(x int){x=42;return}",
		"void":      "func f(){println(42)}",
		"generic":   "func f[T any](){println(42)}",
		"receiver":  "func (r *R[T]) f(){println(42)}",
		"label":     "func f(){L: println(42)}",
		"goto":      "func f(){goto L; L: println(42)}",
		"closure":   "func f(){func(){println(42)}()}",
		"directive": "//go:noinline\nfunc f(){println(42)}",
		"line":      "func f(){\n//line x:1\nprintln(42)}",
		"blockline": "func f(){/*line x:1*/println(42)}",
		"global":    "var x=42",
	}
	for _, row := range strings.Split(strings.TrimSpace(string(data)), "\n")[1:] {
		a := strings.Fields(row)
		src := "package p\n" + funcs[a[0]]
		i := strings.Index(src, "42")
		e := Edit{File: "x.go", Start: i, End: i + 2, After: "43"}
		switch a[1] {
		case "probe":
			e.Site = &Site{}
		case "static":
			e.MissingReturn = true
		case "outside":
			e.End = len(src) + 1
		}
		other := e
		other.After = "44"
		edits := []*Edit{&e}
		if a[2] == "two" {
			edits = append(edits, &other)
		}
		ids := map[*Edit]int{}
		out := BatchSchemata([]byte(src), edits, ids)
		want := 0
		if a[1] == "plain" && (a[0] == "ordinary" || a[0] == "named" || a[0] == "void") {
			want = len(edits)
		}
		if len(ids) != want || want == 0 && out != nil || want > 0 && (ids[&e] != 1 || !strings.Contains(string(out), "43") || !strings.Contains(string(out), "42") || want == 2 && (ids[&other] != 2 || !strings.Contains(string(out), "44"))) {
			t.Errorf("%s: %v %s", row, ids, out)
		}
		if out != nil {
			if _, err := parser.ParseFile(token.NewFileSet(), "x.go", out, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestBatchExclusions(t *testing.T) {
	for _, body := range []string{
		"func f(x int){x,y:=42,1;_,_=x,y}",
		"func f()(x int){x,y:=42,1;_=y;return}",
		"type R int; func (x R) f(){x,y:=42,1;_,_=x,y}",
		"var a=g(); func g()int{return f()}; func f()int{return 42}",
		"//line other.go:1\n\nfunc f()int{return 42}",
		"/*line other.go:1*/\n\nfunc f()int{return 42}",
		"func f()int{" + strings.Repeat(" ", 65536) + "return 42}",
	} {
		src := "package p\n" + body
		i := strings.Index(src, "42")
		if BatchSchemata([]byte(src), []*Edit{{Start: i, End: i + 2, After: "43"}}, map[*Edit]int{}) != nil {
			t.Errorf("accepted %.55s", body)
		}
	}
}

func TestBatchLimitsAndDiagnostic(t *testing.T) {
	src := []byte("package p\nfunc f() int {return 42}")
	i := strings.Index(string(src), "return")
	var edits []*Edit
	for range 501 {
		edits = append(edits, &Edit{Start: i, End: i + 9, After: "return 43"})
	}
	ids := map[*Edit]int{}
	out := BatchSchemata(src, edits, ids)
	if len(ids) != 500 || ids[edits[500]] != 0 {
		t.Fatal(len(ids))
	}
	b := &Batch{prefix: "test"}
	ids = map[*Edit]int{}
	limited := b.Schemata(src, edits, ids, false, len(out)/2)
	if len(limited) > len(out)/2 || len(ids) == 0 || len(ids) >= 500 {
		t.Fatal(len(ids), len(limited))
	}
	edits[0].After = ""
	diag := b.Schemata(src, edits[:2], map[*Edit]int{}, true, MaxBatchBytes)
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, "x.go", append(diag, []byte("\nfunc testBatchMutantID()int{return 0}")...), 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = (&types.Config{}).Check("p", fs, []*ast.File{f}, nil)
	if err == nil || !strings.Contains(err.Error(), "tmt-batch-default.go:") || !strings.Contains(err.Error(), "missing return") {
		t.Fatalf("%v: %s", err, diag)
	}
}

func TestBatchInitializerAcrossFiles(t *testing.T) {
	dir := t.TempDir()
	src := "package p\nfunc f()int{return 42}"
	for name, data := range map[string]string{"a.go": "package p\nvar a=g();func g()int{return f()}", "b.go": src} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b := NewBatch(Package{Name: "p", Dir: dir})
	if b == nil || !b.excluded["f"] || !b.excluded["g"] {
		t.Fatal(b)
	}
}

func TestBatchSchemataExcludesInitDependentFunc(t *testing.T) {
	src := []byte(`package p
type Foo struct{}
type Bar struct{}
var X = NewFoo()
func NewFoo() int { return Foo{}.String()+10 }
func (Foo) String() int { return 11 }
func (Bar) String() int { return 12 }
var Y = via(Foo{})
func via(v interface{Set() int}) int { return v.Set() }
func (Foo) Set() int {return 13}
func (Bar) Set() int {return 14}
func (Bar) NewFoo() int {return 15}
var Z = Foo{}.Value
func (Foo) Value() int {return 16}
`)
	var edits []*Edit
	for _, n := range []string{"10", "11", "12", "13", "14", "15", "16"} {
		i := strings.Index(string(src), n)
		edits = append(edits, &Edit{Start: i, End: i + 2, After: "99"})
	}
	ids := map[*Edit]int{}
	BatchSchemata(src, edits, ids)
	if len(ids) != 2 || ids[edits[2]] != 1 || ids[edits[5]] != 2 {
		t.Fatal(ids)
	}
}

func TestBatchRedeclaredPlatformTypes(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"p_darwin.go": "package p; type Platform = A",
		"p_linux.go":  "package p; type Platform = B",
		"p.go":        "package p; type A struct{}; type B struct{}; func(A) Value()int{return 1};func(B) Value()int{return 2};var X=Platform{}.Value()",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b := NewBatch(Package{Name: "p", Dir: dir})
	if b == nil || !b.excluded["A.Value"] || !b.excluded["B.Value"] {
		t.Fatal(b)
	}
}
