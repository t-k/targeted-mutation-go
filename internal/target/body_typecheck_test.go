package target

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestBodyTypecheckPICT(t *testing.T) {
	data, err := os.ReadFile("../../verification/pict/perf-body-typecheck.tsv")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range strings.Split(strings.TrimSpace(string(data)), "\n")[1:] {
		t.Run(row, func(t *testing.T) {
			fields := strings.Fields(row)
			context, kind, raw := fields[0], fields[1], fields[2] == "yes"
			head := map[string]string{"plain": "func F", "method": "func (r *S) F", "generic": "func F[T any]", "genericMethod": "func (r R[T]) F", "label": "func F", "global": "var F = func"}[context]
			body, before, after := "return uint64(0)", "uint64(0)", "-1"
			switch kind {
			case "overflow":
				body, before, after = "return 1<<63", "63", "64"
			case "pointer":
				body, before, after = "return ^uint64(0)", "^", "&"
			case "block", "case":
				body, before, after = "switch x {case 1: {return 2}; default: return 3}", "return 2", ""
				if kind == "case" {
					before = "return 3"
				}
			case "unused":
				body, before, after = "y:=x; return y", "return y", "return 0"
			case "shadow":
				body, before, after = "z:=uint64(0); _ = z+1; return x", "z:=uint64(0); _ = z+1", "_ = z + (-1)"
			case "valid":
				after = "x"
			case "syntax":
				after = "("
			}
			if context == "label" {
				body = "goto L; L: " + body
			}
			src := "package p; var z int; type R[T any] int; type S int; " + head + "(x uint64) uint64 {" + body + "}"
			fs := token.NewFileSet()
			tree, err := parser.ParseFile(fs, "p.go", src, 0)
			if err != nil {
				t.Fatal(err)
			}
			pkg, err := new(types.Config).Check("p", fs, []*ast.File{tree}, nil)
			if err != nil {
				t.Fatal(err)
			}
			i := strings.LastIndex(src, before)
			file := &File{Data: []byte(src), Edits: []Edit{{Start: i, End: i + len(before), After: after}}}
			e := newSourceEdits(file, fs.File(tree.Pos()), &packages.Package{Types: pkg, Fset: fs}, nil, raw, false, nil)
			e.checkBodies(tree)
			want := strconv.IntSize == 64 && !raw && (context == "plain" || context == "method") && kind != "unused" && kind != "valid" && kind != "syntax" && kind != "shadow"
			if (file.Edits[0].StaticNonViable() != "") != want {
				t.Fatalf("want static rejection %v", want)
			}
		})
	}
}

func TestAnalysisStaticRejectionsCompile(t *testing.T) {
	if testing.Short() || strconv.IntSize != 64 {
		t.Skip("compiles every rejected overlay")
	}
	pkgs, err := Discover(t.Context(), ".", []string{"../analysis"}, "", nil, Discovery{Full: true})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	overlay, source := filepath.Join(dir, "overlay.json"), filepath.Join(dir, "edited.go")
	compile := func() ([]byte, error) {
		return exec.CommandContext(t.Context(), "go", "test", "-vet=off", "-run=^$", "-overlay", overlay, "../analysis").CombinedOutput()
	}
	write := func(path string, b []byte) {
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(overlay, []byte("{}"))
	if out, err := compile(); err != nil {
		t.Fatalf("baseline %v: %s", err, out)
	}
	counts := map[string]int{}
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			b, err := json.Marshal(map[string]any{"Replace": map[string]string{file.Path: source}})
			if err != nil {
				t.Fatal(err)
			}
			write(overlay, b)
			for _, edit := range file.Edits {
				if edit.StaticNonViable() == "" {
					continue
				}
				counts[edit.Kind]++
				write(source, []byte(string(file.Data[:edit.Start])+edit.After+string(file.Data[edit.End:])))
				out, err := compile()
				if err == nil || !strings.Contains(string(out), "[build failed]") || !hasBodyDiagnostic(string(out), filepath.Base(file.Path)) {
					t.Errorf("%s:%d %s %q -> %q: %v %s", file.Path, edit.Line, edit.Kind, edit.Before, edit.After, err, out)
				}
			}
		}
	}
	t.Log(counts)
	for _, kind := range []string{"integer-step", "source-operator", "empty-block", "empty-case"} {
		if counts[kind] == 0 {
			t.Errorf("missing %s rejections", kind)
		}
	}
}

func hasBodyDiagnostic(output, name string) bool {
	for _, line := range strings.Split(output, "\n") {
		if (strings.Contains(line, "edited.go:") || strings.Contains(line, name+":")) && !strings.Contains(line, "not used") {
			return true
		}
	}
	return false
}

func TestBodyCheckFallback(t *testing.T) {
	for _, tc := range []struct {
		name, src, after, decl string
		count                  int
	}{
		{"adjacent", "func a(nil int){}\nfunc b(err error) error { return err }", "nil", "", 1},
		{"shadow", "func b(err uint64) uint64 { return err }", "-1", "uint64", 1},
		{"large", "func b(err uint64) uint64 {" + strings.Repeat(" ", 65536) + "return err }", "-1", "", 1},
		{"many", "func b(err uint64) uint64 { return err }", "-1", "", 501},
		{"syntax", "func b(err uint64) uint64 { return err }", "(", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "package p; " + tc.src
			fs := token.NewFileSet()
			tree, err := parser.ParseFile(fs, "p.go", src, 0)
			if err != nil {
				t.Fatal(err)
			}
			pkg, err := new(types.Config).Check("p", fs, []*ast.File{tree}, nil)
			if err != nil {
				t.Fatal(err)
			}
			i := strings.LastIndex(src, "err")
			file := &File{Data: []byte(src), Edits: make([]Edit, tc.count)}
			for j := range file.Edits {
				file.Edits[j] = Edit{Start: i, End: i + 3, After: tc.after}
			}
			dir := t.TempDir()
			if tc.decl != "" {
				write(t, dir, "p_test.go", "package p; type "+tc.decl+" = int")
			}
			e := newSourceEdits(file, fs.File(tree.Pos()), &packages.Package{Types: pkg, Fset: fs}, nil, false, false, samePackageTestDecls(dir, "p"))
			e.checkBodies(tree)
			if file.Edits[0].StaticNonViable() != "" {
				t.Error("unexpected static rejection")
			}
			fs.Iterate(func(f *token.File) bool {
				if f.Name() != "p.go" {
					t.Error("temporary file retained")
				}
				return true
			})
		})
	}
}
