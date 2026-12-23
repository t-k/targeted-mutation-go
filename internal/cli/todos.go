package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
	"github.com/t-k/targeted-mutation-go/internal/reporting"
)

func validateEmitTodosPath(path string) error {
	if !strings.HasSuffix(path, "_test.go") {
		return fmt.Errorf("--emit-todos path %q must end with _test.go", path)
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("refusing to overwrite existing path %q", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect --emit-todos path %q: %w", path, err)
	}
	return nil
}

// todoFuncName returns a stub name that depends only on the finding itself, not
// on its position in the current report, so repeated runs produce the same name
// for the same gap.
func todoFuncName(g campaign.Finding) string {
	key := g.ID
	if key == "" {
		key = fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%s\x00%s", g.Status, g.File, g.Line, g.Column, g.Rule, g.Mutation)
	}
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("TestTMTGap_%s_%s_L%d", hex.EncodeToString(sum[:4]), sanitizeGoIdent(filepath.Base(g.File)), g.Line)
}

// existingDeclarations describes what the Go files next to an --emit-todos
// output already declare.
type existingDeclarations struct {
	funcs   map[string]bool // top-level functions
	others  map[string]bool // top-level vars, consts, and types
	todoIDs map[string]bool // finding IDs recorded by earlier --emit-todos stubs ("// id: <ID>")
}

// scanExistingDeclarations collects package-level identifiers and earlier
// --emit-todos finding IDs from the Go files in dir. Files the go command
// ignores (leading "_" or ".") and files that do not parse are skipped: they
// cannot contribute declarations to a package that builds.
func scanExistingDeclarations(dir string) (existingDeclarations, error) {
	decls := existingDeclarations{funcs: map[string]bool{}, others: map[string]bool{}, todoIDs: map[string]bool{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return decls, nil
		}
		return decls, err
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			continue
		}
		pf, parseErr := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution|parser.ParseComments)
		if parseErr != nil {
			continue
		}
		for _, decl := range pf.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name != nil {
					decls.funcs[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch sp := spec.(type) {
					case *ast.ValueSpec:
						for _, n := range sp.Names {
							decls.others[n.Name] = true
						}
					case *ast.TypeSpec:
						decls.others[sp.Name.Name] = true
					}
				}
			}
		}
		if strings.HasSuffix(name, "_test.go") {
			for _, group := range pf.Comments {
				for _, c := range group.List {
					if id, ok := strings.CutPrefix(c.Text, "// id: "); ok && strings.TrimSpace(id) != "" {
						decls.todoIDs[strings.TrimSpace(id)] = true
					}
				}
			}
		}
	}
	return decls, nil
}

// emitTodosFile writes a Go test skeleton with t.Skip("TODO: ...") stubs for each
// unsuppressed gap whose stub is not already declared in the target directory.
// It returns the number of stubs written and the number of gaps skipped because
// a function with the same stable name already exists. When nothing is left to
// write, it skips creating the file. It refuses to overwrite any existing file,
// directory, or symlink.
func emitTodosFile(path string, report campaign.Report) (int, int, error) {
	if !strings.HasSuffix(path, "_test.go") {
		return 0, 0, fmt.Errorf("--emit-todos path %q must end with _test.go", path)
	}
	var gaps []campaign.Finding
	for _, f := range report.Findings {
		if reporting.IsGap(f.Status) {
			gaps = append(gaps, f)
		}
	}
	if len(gaps) == 0 {
		return 0, 0, nil
	}
	if _, err := os.Lstat(path); err == nil {
		return 0, 0, fmt.Errorf("refusing to overwrite existing path %q", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, 0, fmt.Errorf("inspect --emit-todos path %q: %w", path, err)
	}

	dir := filepath.Dir(path)
	existing, err := scanExistingDeclarations(dir)
	if err != nil {
		return 0, 0, err
	}
	used := make(map[string]bool, len(existing.funcs)+len(existing.others))
	for n := range existing.funcs {
		used[n] = true
	}
	for n := range existing.others {
		used[n] = true
	}
	type todoStub struct {
		name string
		gap  campaign.Finding
	}
	var stubs []todoStub
	skipped := 0
	for _, g := range gaps {
		base := todoFuncName(g)
		if existing.funcs[base] || (g.ID != "" && existing.todoIDs[SanitizeInline(g.ID)]) {
			// A previous --emit-todos run already declared this gap's stub,
			// possibly under an older name (the stub records "// id: <ID>").
			skipped++
			continue
		}
		name := base
		for n := 2; used[name]; n++ {
			name = fmt.Sprintf("%s_%d", base, n)
		}
		used[name] = true
		stubs = append(stubs, todoStub{name: name, gap: g})
	}
	if len(stubs) == 0 {
		return 0, skipped, nil
	}
	pkgName := inferTestPackageName(dir)

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "package %s\n\n", pkgName)
	buf.WriteString("import \"testing\"\n\n")
	for _, stub := range stubs {
		g, fnName := stub.gap, stub.name
		loc := reporting.FormatLocation(SanitizeInline(g.File), g.Line, g.Column)
		fmt.Fprintf(&buf, "// %s at %s\n", strings.ToUpper(strings.ReplaceAll(g.Status, "-", " ")), loc)
		if g.Expression != "" {
			fmt.Fprintf(&buf, "// expression: %s\n", SanitizeInline(g.Expression))
		}
		if mutation := g.MutationText(); mutation != "" {
			fmt.Fprintf(&buf, "// mutation: %s\n", SanitizeInline(mutation))
		}
		for _, hint := range todoHints(g) {
			fmt.Fprintf(&buf, "// %s\n", hint)
		}
		if len(g.Packages) > 0 {
			pkgs := make([]string, len(g.Packages))
			for idx, pName := range g.Packages {
				pkgs[idx] = SanitizeInline(pName)
			}
			fmt.Fprintf(&buf, "// test packages: %s\n", strings.Join(pkgs, ", "))
		}
		if len(g.Tests) > 0 {
			tests := make([]string, len(g.Tests))
			for idx, tName := range g.Tests {
				tests[idx] = SanitizeInline(tName)
			}
			fmt.Fprintf(&buf, "// source tests: %s\n", strings.Join(tests, ", "))
		}
		if g.ID != "" {
			fmt.Fprintf(&buf, "// id: %s\n", SanitizeInline(g.ID))
		}
		msg := fmt.Sprintf("TODO: cover %s at %s", g.Status, loc)
		if g.Rule != "" {
			msg += fmt.Sprintf(" (%s)", SanitizeInline(g.Rule))
		}
		if g.ID != "" {
			msg += fmt.Sprintf(" [%s]", SanitizeInline(g.ID))
		}
		fmt.Fprintf(&buf, "func %s(t *testing.T) {\n", fnName)
		fmt.Fprintf(&buf, "\tt.Skip(%q)\n", msg)
		buf.WriteString("}\n\n")
	}

	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		return 0, 0, fmt.Errorf("format generated --emit-todos file %q: %w", path, err)
	}

	if err := os.MkdirAll(dir, 0755); err != nil {
		return 0, 0, fmt.Errorf("create directory for %q: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return 0, 0, fmt.Errorf("create --emit-todos file %q: %w", path, err)
	}
	if _, err := f.Write(formatted); err != nil {
		f.Close()
		_ = os.Remove(path)
		return 0, 0, fmt.Errorf("write --emit-todos file %q: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return 0, 0, fmt.Errorf("close --emit-todos file %q: %w", path, err)
	}
	return len(stubs), skipped, nil
}

// todoHints returns what the report knows about the input that closes the gap.
func todoHints(g campaign.Finding) []string {
	var hints []string
	if thresholds := thresholdsText(g); thresholds != "" {
		hints = append(hints, thresholds)
	}
	if g.Witness != nil {
		hints = append(hints, witnessText(g.Witness))
	}
	if g.SourceWitness != nil {
		hints = append(hints, sourceWitnessText(g.SourceWitness))
	}
	// Comparisons without a constant have their hint only in the detail.
	for line := range strings.FieldsFuncSeq(g.Detail, func(r rune) bool { return r == '\n' || r == ';' }) {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "distinguishing ") {
			hints = append(hints, SanitizeInline(line))
		}
	}
	// Without --suggest-assertions, the tests that reach the gap are not known.
	if g.Status == "assertion-gap" && g.Witness == nil && len(g.Tests) == 0 && !strings.Contains(g.Detail, "assertion suggestions incomplete") {
		if g.Observed != nil {
			hints = append(hints, witnessText(g.Observed), "a test already uses this input; pass --suggest-assertions to find it")
		} else {
			hints = append(hints, "pass --suggest-assertions to find the distinguishing input and the tests that use it")
		}
	}
	return hints
}

func inferTestPackageName(dir string) string {
	// Prefer build-constraint-aware package resolution so //go:build ignore files are skipped.
	if bpkg, err := build.Default.ImportDir(dir, 0); err == nil && bpkg.Name != "" {
		if len(bpkg.XTestGoFiles) > 0 && len(bpkg.TestGoFiles) == 0 && len(bpkg.GoFiles) == 0 {
			return bpkg.Name + "_test"
		}
		return bpkg.Name
	}
	entries, err := os.ReadDir(dir)
	if err == nil {
		fset := token.NewFileSet()
		var prodPkg string
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
				continue
			}
			full := filepath.Join(dir, entry.Name())
			pf, parseErr := parser.ParseFile(fset, full, nil, parser.PackageClauseOnly)
			if parseErr != nil || pf.Name == nil || pf.Name.Name == "" {
				continue
			}
			if strings.HasSuffix(entry.Name(), "_test.go") {
				return pf.Name.Name
			}
			if prodPkg == "" {
				prodPkg = pf.Name.Name
			}
		}
		if prodPkg != "" {
			return prodPkg
		}
	}
	base := strings.ToLower(sanitizeGoIdent(filepath.Base(dir)))
	if base == "" || !unicode.IsLetter(rune(base[0])) || token.Lookup(base) != token.IDENT {
		return "tmt_todo_test"
	}
	return base
}

func sanitizeGoIdent(s string) string {
	s = strings.TrimSuffix(s, ".go")
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), "_")
	if res == "" {
		return "File"
	}
	return res
}
