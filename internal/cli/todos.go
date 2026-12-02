package cli

import (
	"bytes"
	"errors"
	"fmt"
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

// emitTodosFile writes a Go test skeleton with t.Skip("TODO: ...") stubs for each
// unsuppressed gap. When there are 0 gaps, it skips creating the file and returns (0, nil).
// It refuses to overwrite any existing file, directory, or symlink.
func emitTodosFile(path string, report campaign.Report) (int, error) {
	if !strings.HasSuffix(path, "_test.go") {
		return 0, fmt.Errorf("--emit-todos path %q must end with _test.go", path)
	}
	var gaps []campaign.Finding
	for _, f := range report.Findings {
		if reporting.IsGap(f.Status) {
			gaps = append(gaps, f)
		}
	}
	if len(gaps) == 0 {
		return 0, nil
	}
	if _, err := os.Lstat(path); err == nil {
		return 0, fmt.Errorf("refusing to overwrite existing path %q", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("inspect --emit-todos path %q: %w", path, err)
	}

	dir := filepath.Dir(path)
	pkgName := inferTestPackageName(dir)

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "package %s\n\n", pkgName)
	buf.WriteString("import \"testing\"\n\n")
	for i, g := range gaps {
		fnName := fmt.Sprintf("TestTMTGap_%03d_%s_L%d", i+1, sanitizeGoIdent(filepath.Base(g.File)), g.Line)
		loc := reporting.FormatLocation(SanitizeInline(g.File), g.Line, g.Column)
		fmt.Fprintf(&buf, "// %s at %s\n", strings.ToUpper(strings.ReplaceAll(g.Status, "-", " ")), loc)
		if g.Expression != "" {
			fmt.Fprintf(&buf, "// expression: %s\n", SanitizeInline(g.Expression))
		}
		if g.Mutation != "" {
			fmt.Fprintf(&buf, "// mutation: %s\n", SanitizeInline(g.Mutation))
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
		return 0, fmt.Errorf("format generated --emit-todos file %q: %w", path, err)
	}

	if err := os.MkdirAll(dir, 0755); err != nil {
		return 0, fmt.Errorf("create directory for %q: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return 0, fmt.Errorf("create --emit-todos file %q: %w", path, err)
	}
	if _, err := f.Write(formatted); err != nil {
		f.Close()
		_ = os.Remove(path)
		return 0, fmt.Errorf("write --emit-todos file %q: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("close --emit-todos file %q: %w", path, err)
	}
	return len(gaps), nil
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
