package target

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// instrumentAndVet は Discover の結果を計装して一時ディレクトリへ書き出し、go vet が通ることを確かめる。
func instrumentAndVet(t *testing.T, dir string, pkg Package, sources map[string]string, goMod string) string {
	t.Helper()
	runDir := t.TempDir()
	write(t, runDir, "go.mod", goMod)
	for name, contents := range sources {
		write(t, runDir, name, contents)
	}
	id := 0
	for _, f := range pkg.Files {
		for _, s := range f.Sites {
			s.ID = id
			id++
		}
		write(t, runDir, filepath.Base(f.Path), string(Rewrite(f, pkg.Prefix)))
	}
	for _, r := range Runtime(pkg) {
		write(t, runDir, filepath.Base(r.Path), string(r.Data))
	}
	vet := exec.Command("go", "vet", "./...")
	vet.Dir = runDir
	if out, err := vet.CombinedOutput(); err != nil {
		t.Fatalf("instrumented go vet failed: %v\n%s", err, out)
	}
	return runDir
}

func discoverFull(t *testing.T, dir string) []Package {
	t.Helper()
	pkgs, err := Discover(context.Background(), dir, []string{"."}, "", nil, Discovery{Full: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("expected 1 package, got %d", len(pkgs))
	}
	return pkgs
}

// S5: 関数内の型付き const にある true/false をプローブ化しない。
func TestReviewV099TypedLocalConstBoolIsNotProbed(t *testing.T) {
	dir := t.TempDir()
	const goMod = "module example.org/constbool\n\ngo 1.22\n"
	src := `package constbool

func F(x int) bool {
	const c bool = true
	const d bool = false
	return c && x > 0 || d
}

func G(x int) bool {
	const (
		a bool = true
		b
		e      = iota > 1
		f bool = iota > 2 == false
	)
	var v bool = true
	return a && b && e && f && v && x > 0
}
`
	write(t, dir, "go.mod", goMod)
	write(t, dir, "a.go", src)
	pkgs := discoverFull(t, dir)
	var varSite bool
	for _, f := range pkgs[0].Files {
		for _, s := range f.Sites {
			if s.Expression == "true" || s.Expression == "false" {
				line := strings.Split(src, "\n")[s.Line-1]
				if strings.Contains(line, "const") || !strings.Contains(line, "var v") {
					t.Fatalf("boolean literal site inside const declaration at line %d: %q", s.Line, line)
				}
				varSite = true
			}
		}
	}
	if !varSite {
		t.Fatal("expected a probe site for the boolean literal in a var declaration")
	}
	instrumentAndVet(t, dir, pkgs[0], map[string]string{}, goMod)
}

// S6: := の再宣言と複合代入の左辺を読み取りとして数えない。
func TestReviewV099RedeclarationIsNotARead(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/redecl\n\ngo 1.22\n")
	write(t, dir, "a.go", `package redecl

func g() (int, error) { return 0, nil }

func Err() int {
	x, err := g()
	y, err := g()
	if err != nil {
		return 0
	}
	return x + y
}

func Ok(m map[int]bool, a, b int) bool {
	v, ok := m[a]
	w, ok := m[b]
	_, _ = v, w
	return ok
}

func Compound(n int) bool {
	k := n
	k += 1
	return k > 0
}

func Range(xs []int) bool {
	var i int
	for i = range xs {
	}
	return i > 0
}

func Control(a, b int) bool {
	return a > b
}
`)
	pkgs := discoverFull(t, dir)
	controlSite := false
	for _, f := range pkgs[0].Files {
		for _, s := range f.Sites {
			switch s.Expression {
			case "err != nil", "ok", "k > 0", "i > 0":
				if s.CanDropOperands {
					t.Errorf("site %q at line %d must not be droppable", s.Expression, s.Line)
				}
			case "a > b":
				controlSite = controlSite || s.CanDropOperands
			}
		}
		for _, e := range f.Edits {
			switch e.Kind {
			case "condition-constant", "return-boolean":
				switch e.Before {
				case "err != nil", "ok", "k > 0", "i > 0":
					if e.Site != nil {
						t.Errorf("edit %s %q -> %q at line %d must be judged by source, not by probe", e.Kind, e.Before, e.After, e.Line)
					}
				}
			}
		}
	}
	if !controlSite {
		t.Fatal("control comparison over parameters should stay droppable")
	}
}

// Notes: 追加後の再確保で左オペランド編集の Site が失われない。
func TestReviewV099AllBooleanOperandEditsKeepSite(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/operands\n\ngo 1.22\n")
	var b strings.Builder
	b.WriteString("package operands\n\n")
	const n = 40
	for i := range n {
		fmt.Fprintf(&b, "func F%d(a, b bool) { _ = a && b }\n", i)
	}
	write(t, dir, "a.go", b.String())
	pkgs := discoverFull(t, dir)
	total, withSite := 0, 0
	for _, f := range pkgs[0].Files {
		for _, e := range f.Edits {
			if e.Kind != "boolean-operand" {
				continue
			}
			total++
			if e.Site != nil {
				withSite++
			}
		}
	}
	if total != 2*n || withSite != total {
		t.Fatalf("boolean-operand edits: total=%d withSite=%d, want %d with site", total, withSite, 2*n)
	}
}

// Notes: true/false を隠蔽するパッケージでも、プローブの戻り値が反転しない。
func TestReviewV099ShadowedBoolConstantsKeepProbeResults(t *testing.T) {
	const goMod = "module example.org/shadow\n\ngo 1.22\n"
	for _, tc := range []struct{ name, file, decl string }{
		{"false-is-true", "b.go", "package shadow\n\nconst false = 0 == 0\n"},
		{"true-is-false", "b.go", "package shadow\n\nconst true = 0 != 0\n"},
		{"test-file", "b_test.go", "package shadow\n\nconst true = 0 != 0\nconst false = 0 == 0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			src := `package shadow

func And(a, b bool) bool { return a && b }
func Or(a, b bool) bool { return a || b }
func Not(a bool) bool { return !a }
`
			test := `package shadow

import "testing"

func TestTruth(t *testing.T) {
	yes, no := 0 == 0, 0 != 0
	if And(no, yes) || And(yes, no) || !And(yes, yes) {
		t.Fatal("and")
	}
	if Or(no, no) || !Or(yes, no) || !Or(no, yes) {
		t.Fatal("or")
	}
	if Not(yes) || !Not(no) {
		t.Fatal("not")
	}
}
`
			write(t, dir, "go.mod", goMod)
			write(t, dir, "a.go", src)
			write(t, dir, "a_test.go", test)
			write(t, dir, tc.file, tc.decl)
			pkgs := discoverFull(t, dir)
			sites := 0
			for _, f := range pkgs[0].Files {
				sites += len(f.Sites)
			}
			if sites == 0 {
				t.Fatal("expected probe sites")
			}
			runDir := instrumentAndVet(t, dir, pkgs[0], map[string]string{"a_test.go": test, tc.file: tc.decl}, goMod)
			tracePath := filepath.Join(t.TempDir(), "trace.bin")
			if err := os.WriteFile(tracePath, make([]byte, sites*BytesPerSite), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("go", "test", "-count=1", ".")
			cmd.Dir = runDir
			cmd.Env = append(cleanProbeEnv(), "TMT_GO_TRACE="+tracePath)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("instrumented test failed under shadowed booleans: %v\n%s", err, out)
			}
		})
	}
}

func cleanProbeEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "TMT_GO_TRACE=") || strings.HasPrefix(entry, "TMT_GO_MUTATION=")
	})
}

func TestReviewV099VersionSupportsProbes(t *testing.T) {
	for v, want := range map[string]bool{
		"1.18": true, "1.18.0": true, "1.22.3": true, "1.26.0": true, "2.0": true,
		"1.18rc1": true, "1.18beta2": true, "1.17rc1": false,
		"1.17": false, "1.17.13": false, "1.9": false, "1": false,
		"": false, "garbage": false, "1.x": false, "go1.22": false,
	} {
		if got := versionSupportsProbes(v); got != want {
			t.Errorf("versionSupportsProbes(%q) = %v, want %v", v, got, want)
		}
	}
}

// パッケージ名を参照する式を捨てると import が未使用になるので、CanDropOperands にしない。
func TestReviewV099PackageReferenceIsNotDroppable(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "go.mod", "module example.org/pkgref\n\ngo 1.22\n")
	write(t, dir, "a.go", `package pkgref

import "math"

func Over(x int) bool { return x > math.MaxInt8 }

func Flag(x float64) bool {
	if x > math.Pi {
		return true
	}
	return false
}
`)
	pkgs := discoverFull(t, dir)
	seen := 0
	for _, f := range pkgs[0].Files {
		for _, s := range f.Sites {
			if strings.Contains(s.Expression, "math.") {
				seen++
				if s.CanDropOperands {
					t.Errorf("site %q at line %d must not be droppable", s.Expression, s.Line)
				}
			}
		}
		for _, e := range f.Edits {
			if (e.Kind == "condition-constant" || e.Kind == "return-boolean") && strings.Contains(e.Before, "math.") && e.Site != nil {
				t.Errorf("edit %s %q -> %q must be judged by source, not by probe", e.Kind, e.Before, e.After)
			}
		}
	}
	if seen == 0 {
		t.Fatal("expected probe sites over package-qualified operands")
	}
}

// プローブが新しい識別子（<prefix>True など）を増やさず、同じパッケージのテストの宣言と衝突しない。
func TestReviewV099ProbeBoolsDoNotCollideWithTestDecls(t *testing.T) {
	dir := t.TempDir()
	const goMod = "module example.org/collide\n\ngo 1.22\n"
	write(t, dir, "go.mod", goMod)
	write(t, dir, "a.go", "package collide\n\nfunc And(a, b bool) bool { return a && b }\nfunc Not(a bool) bool { return !a }\n")
	pkgs := discoverFull(t, dir)
	prefix := pkgs[0].Prefix
	test := fmt.Sprintf("package collide\n\nconst %sTrue, %sFalse = 1, 2\n", prefix, prefix)
	instrumentAndVet(t, dir, pkgs[0], map[string]string{"a_test.go": test}, goMod)
}
