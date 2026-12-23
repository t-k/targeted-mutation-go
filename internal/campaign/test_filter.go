package campaign

import (
	"go/ast"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// testFilter tells which top-level tests --test and --skip-test leave out
// completely. Expressions with "/" select subtests, whose parent still runs up to
// them, so they leave out nothing here.
type testFilter struct{ run, skip []*regexp.Regexp }

func newTestFilter(run, skip string) testFilter {
	return testFilter{run: topLevelPatterns(run), skip: topLevelPatterns(skip)}
}

// topLevelPatterns returns the alternatives of a go test expression, or nil if
// it can not be decided from the name of a top-level test.
func topLevelPatterns(expr string) []*regexp.Regexp {
	if expr == "" || strings.Contains(expr, "/") {
		return nil
	}
	var patterns []*regexp.Regexp
	for _, alternative := range splitTestRunAlternatives(expr) {
		pattern, err := regexp.Compile(normalizeTestRunSegment(strings.Join(alternative, "/")))
		if err != nil {
			return nil
		}
		patterns = append(patterns, pattern)
	}
	return patterns
}

func (f testFilter) excludes(name string) bool {
	matches := func(patterns []*regexp.Regexp) bool {
		return slices.ContainsFunc(patterns, func(pattern *regexp.Regexp) bool { return pattern.MatchString(name) })
	}
	return matches(f.skip) || len(f.run) != 0 && !matches(f.run)
}

// removeExcludedTests deletes the test functions that never run from the files of
// one package directory, and the os/exec imports only they used. Everything else
// may still run: helpers, TestMain, init, methods, variable initializers, and test
// functions that other code mentions by name.
func removeExcludedTests(files []*ast.File, filter testFilter) {
	mentions := make(map[string]int)
	for _, file := range files {
		for _, decl := range file.Decls {
			countIdentifiers(decl, mentions)
		}
	}
	for _, file := range files {
		removed := make(map[string]int)
		file.Decls = slices.DeleteFunc(file.Decls, func(decl ast.Decl) bool {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !testFunctionName(fn.Name.Name) || mentions[fn.Name.Name] != 1 || !filter.excludes(fn.Name.Name) {
				return false
			}
			countIdentifiers(fn, removed)
			return true
		})
		kept := make(map[string]int)
		for _, decl := range file.Decls {
			if gen, ok := decl.(*ast.GenDecl); !ok || len(gen.Specs) == 0 || !isImport(gen.Specs[0]) {
				countIdentifiers(decl, kept)
			}
		}
		file.Imports = slices.DeleteFunc(file.Imports, func(spec *ast.ImportSpec) bool {
			if path, err := strconv.Unquote(spec.Path.Value); err != nil || path != "os/exec" {
				return false
			}
			name := "exec"
			if spec.Name != nil {
				name = spec.Name.Name
			}
			return removed[name] != 0 && kept[name] == 0
		})
	}
}

func isImport(spec ast.Spec) bool {
	_, ok := spec.(*ast.ImportSpec)
	return ok
}

func testFunctionName(name string) bool {
	return name != "TestMain" && (strings.HasPrefix(name, "Test") || strings.HasPrefix(name, "Example") || strings.HasPrefix(name, "Fuzz"))
}

func countIdentifiers(node ast.Node, counts map[string]int) {
	ast.Inspect(node, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			counts[id.Name]++
		}
		return true
	})
}
