package campaign

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type coverBlock struct {
	startLine, startCol int
	endLine, endCol     int
	count               int
}

type coverageIndex struct {
	blocks map[string][]coverBlock
}

func parseCoverProfile(path string) coverageIndex {
	data, err := os.ReadFile(path)
	if err != nil {
		return coverageIndex{}
	}
	idx := coverageIndex{blocks: make(map[string][]coverBlock)}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	first := true
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if first {
			first = false
			if strings.HasPrefix(line, "mode:") {
				continue
			}
		}
		if line == "" {
			continue
		}
		// Format: file.go:startLine.startCol,endLine.endCol numStmt count
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		count, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		colon := strings.LastIndexByte(fields[0], ':')
		if colon <= 0 {
			continue
		}
		fileKey := fields[0][:colon]
		rangeSpec := fields[0][colon+1:]
		startSpec, endSpec, ok := strings.Cut(rangeSpec, ",")
		if !ok {
			continue
		}
		startLineStr, startColStr, ok := strings.Cut(startSpec, ".")
		if !ok {
			continue
		}
		endLineStr, endColStr, ok := strings.Cut(endSpec, ".")
		if !ok {
			continue
		}
		startLine, err1 := strconv.Atoi(startLineStr)
		startCol, err2 := strconv.Atoi(startColStr)
		endLine, err3 := strconv.Atoi(endLineStr)
		endCol, err4 := strconv.Atoi(endColStr)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || startLine <= 0 || endLine < startLine {
			continue
		}
		idx.blocks[fileKey] = append(idx.blocks[fileKey], coverBlock{
			startLine: startLine,
			startCol:  startCol,
			endLine:   endLine,
			endCol:    endCol,
			count:     count,
		})
	}
	return idx
}

func posAtOrAfter(line, col, refLine, refCol int) bool {
	return line > refLine || (line == refLine && col >= refCol)
}

// isUncovered reports true only when an uncovered coverprofile block (count == 0)
// strictly encloses the edit's start position (line:col) and endLine, and no
// overlapping block on those lines was executed (count > 0). This avoids pruning
// control-flow headers such as switch case labels that precede the block's startCol.
func (c coverageIndex) isUncovered(pkgPath, filePath string, startLine, startCol, endLine int) bool {
	if len(c.blocks) == 0 || pkgPath == "" || filePath == "" || startLine <= 0 || startCol <= 0 {
		return false
	}
	if endLine < startLine {
		endLine = startLine
	}
	key := pkgPath + "/" + filepath.Base(filePath)
	blocks := c.blocks[key]
	if len(blocks) == 0 {
		return false
	}
	enclosed := false
	for _, b := range blocks {
		overlaps := b.startLine <= endLine && startLine <= b.endLine
		if !overlaps {
			continue
		}
		if b.count > 0 {
			return false
		}
		if posAtOrAfter(startLine, startCol, b.startLine, b.startCol) && endLine <= b.endLine {
			enclosed = true
		}
	}
	return enclosed
}

// isCovered reports true only when an overlapping coverprofile block for the
// edit's location was actually executed (count > 0). Unlike isUncovered (which
// is conservative for pruning), isCovered requires positive execution evidence
// for --require-reached.
func (c coverageIndex) isCovered(pkgPath, filePath string, startLine, startCol, endLine int) bool {
	if len(c.blocks) == 0 || pkgPath == "" || filePath == "" || startLine <= 0 {
		return false
	}
	if endLine < startLine {
		endLine = startLine
	}
	key := pkgPath + "/" + filepath.Base(filePath)
	blocks := c.blocks[key]
	if len(blocks) == 0 {
		return false
	}
	for _, b := range blocks {
		if b.count <= 0 {
			continue
		}
		if startLine < b.startLine || startLine > b.endLine {
			continue
		}
		if startCol > 0 {
			if startLine == b.startLine && startCol < b.startCol {
				continue
			}
			if startLine == b.endLine && b.endCol > 0 && startCol > b.endCol {
				continue
			}
		}
		return true
	}
	return false
}

// resolveTestPackageDeps maps each target package path to the set of test packages
// whose transitive test dependencies include that target package, plus the union of all tested deps
// and the active (build-tag-matched) test files per test package.
func (s *session) resolveTestPackageDeps(ctx context.Context) (map[string]bool, map[string][]string, map[string][]string) {
	args := append([]string{"list", "-deps", "-test", "-json"}, s.buildFlags()...)
	args = append(args, s.testPatterns()...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Env, cmd.Dir = cleanEnv(), s.cfg.Dir
	outcome := configureProcessGrace(cmd, s.killGrace())
	out, err := outputWithCleanup(ctx, cmd, 0, outcome)
	if err != nil {
		return nil, nil, nil
	}
	deps := make(map[string]bool)
	testDeps := make(map[string]map[string]bool) // targetPkg -> set of testPkgs
	activeTestFiles := make(map[string][]string) // testPkg -> build-matched *_test.go files
	addDep := func(targetPkg, testPkg string) {
		if targetPkg == "" || testPkg == "" {
			return
		}
		if testDeps[targetPkg] == nil {
			testDeps[targetPkg] = make(map[string]bool)
		}
		testDeps[targetPkg][testPkg] = true
	}
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg struct {
			ImportPath   string
			Dir          string
			ForTest      string
			Deps         []string
			TestGoFiles  []string
			XTestGoFiles []string
		}
		if err := decoder.Decode(&pkg); err != nil {
			break
		}
		if pkg.ImportPath != "" {
			deps[pkg.ImportPath] = true
		}
		if pkg.Dir != "" && (len(pkg.TestGoFiles) > 0 || len(pkg.XTestGoFiles) > 0) {
			key := pkg.ForTest
			if key == "" {
				key = pkg.ImportPath
			}
			if key != "" {
				for _, name := range append(append([]string(nil), pkg.TestGoFiles...), pkg.XTestGoFiles...) {
					full := filepath.Join(pkg.Dir, name)
					if !slices.Contains(activeTestFiles[key], full) {
						activeTestFiles[key] = append(activeTestFiles[key], full)
					}
				}
			}
		}
		if pkg.ForTest != "" {
			addDep(pkg.ForTest, pkg.ForTest)
			for _, d := range pkg.Deps {
				// Strip " [pkg.test]" suffix if present.
				if base, _, hasBracket := strings.Cut(d, " ["); hasBracket {
					d = base
				}
				addDep(d, pkg.ForTest)
			}
		}
	}
	result := make(map[string][]string, len(testDeps))
	for targetPkg, set := range testDeps {
		list := make([]string, 0, len(set))
		for tp := range set {
			list = append(list, tp)
		}
		slices.Sort(list)
		// Put targetPkg itself first so fast local unit tests kill mutants before external importers.
		if idx := slices.Index(list, targetPkg); idx > 0 {
			list = slices.Delete(list, idx, idx+1)
			list = append([]string{targetPkg}, list...)
		}
		result[targetPkg] = list
	}
	return deps, result, activeTestFiles
}

// detectSubprocessTestedPackages identifies target packages whose tests spawn
// subprocesses (such as using os.Args[0] for anything but its text, running `go build`/`go run`,
// calling os.StartProcess/syscall.ForkExec, or testing a `main` package via
// os/exec). Go's -coverprofile on the parent test binary does not capture
// coverage from child processes, so coverage-only source pruning must be
// disabled for these packages. Test functions that --test or --skip-test leave
// out completely do not count.
//
// Only mutation target packages (s.packages) are marked affected; standard
// library packages and external/non-target dependencies are excluded.
func (s *session) detectSubprocessTestedPackages() (map[string]bool, []string) {
	targetPkgs := make(map[string]bool, len(s.packages))
	mainTargetPkgs := make(map[string]bool)
	for _, pkg := range s.packages {
		if pkg.Path == "" {
			continue
		}
		targetPkgs[pkg.Path] = true
		if pkg.Name == "main" {
			mainTargetPkgs[pkg.Path] = true
		}
	}
	if len(targetPkgs) == 0 {
		return nil, nil
	}
	filter := newTestFilter(s.cfg.TestRun, s.cfg.SkipTest)
	subprocessFilesByPkg := make(map[string][]string)
	for _, tp := range s.testPackages {
		if tp.Dir == "" || tp.Path == "" {
			continue
		}
		isMainPkg := tp.Name == "main" || mainTargetPkgs[tp.Path]
		var files []string
		if s.activeTestFiles != nil {
			files = filterSubprocessTestFiles(s.activeTestFiles[tp.Path], isMainPkg, filter)
		} else {
			files = dirSubprocessTestFiles(tp.Dir, isMainPkg, s.cfg.Tags, filter)
		}
		if len(files) > 0 {
			subprocessFilesByPkg[tp.Path] = files
		}
	}
	if len(subprocessFilesByPkg) == 0 {
		return nil, nil
	}
	affected := make(map[string]bool)
	triggerSet := make(map[string]bool)
	recordTriggers := func(testPkg string) {
		for _, f := range subprocessFilesByPkg[testPkg] {
			triggerSet[s.rel(f)] = true
		}
	}
	for tp := range subprocessFilesByPkg {
		if targetPkgs[tp] {
			affected[tp] = true
			recordTriggers(tp)
		}
	}
	for targetPkg, tps := range s.testPkgsForTarget {
		if !targetPkgs[targetPkg] {
			continue
		}
		for _, tp := range tps {
			if len(subprocessFilesByPkg[tp]) > 0 {
				affected[targetPkg] = true
				recordTriggers(tp)
			}
		}
	}
	if len(affected) == 0 {
		return nil, nil
	}
	triggers := make([]string, 0, len(triggerSet))
	for f := range triggerSet {
		triggers = append(triggers, f)
	}
	slices.Sort(triggers)
	return affected, triggers
}

func filterSubprocessTestFiles(paths []string, isMainPkg bool, filter testFilter) []string {
	if len(paths) == 0 {
		return nil
	}
	fset := token.NewFileSet()
	type parsedFile struct {
		path string
		file *ast.File
	}
	parsed := make([]parsedFile, 0, len(paths))
	pkgHasExecImport := false
	for _, fullPath := range paths {
		file, err := parser.ParseFile(fset, fullPath, nil, 0) // isTestingValue needs resolved identifiers
		if err != nil {
			continue
		}
		parsed = append(parsed, parsedFile{path: fullPath, file: file})
		if !pkgHasExecImport {
			for _, imp := range file.Imports {
				if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == "os/exec" {
					pkgHasExecImport = true
					break
				}
			}
		}
	}
	files := make([]*ast.File, len(parsed))
	for i, pf := range parsed {
		files[i] = pf.file
	}
	removeExcludedTests(files, filter)
	var matches []string
	for _, pf := range parsed {
		if fileHasSubprocessTest(pf.file, isMainPkg, pkgHasExecImport) {
			matches = append(matches, pf.path)
		}
	}
	return matches
}

func dirSubprocessTestFiles(dir string, isMainPkg bool, tags string, filter testFilter) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	bctx := build.Default
	if strings.TrimSpace(tags) != "" {
		bctx.BuildTags = strings.FieldsFunc(tags, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	}
	var paths []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		if matched, matchErr := bctx.MatchFile(dir, entry.Name()); matchErr != nil || !matched {
			continue
		}
		paths = append(paths, filepath.Join(dir, entry.Name()))
	}
	return filterSubprocessTestFiles(paths, isMainPkg, filter)
}

func fileHasSubprocessTest(file *ast.File, isMainPkg, pkgHasExecImport bool) bool {
	hasExecImport := false
	execNames := make(map[string]bool)
	osNames := make(map[string]bool)
	syscallNames := make(map[string]bool)
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		alias := filepath.Base(path)
		if imp.Name != nil {
			alias = imp.Name.Name
		}
		switch path {
		case "os/exec":
			hasExecImport = true
			if alias != "_" && alias != "." {
				execNames[alias] = true
			}
		case "os":
			if alias != "_" && alias != "." {
				osNames[alias] = true
			}
		case "syscall":
			if alias != "_" && alias != "." {
				syscallNames[alias] = true
			}
		}
	}
	if isMainPkg && hasExecImport {
		return true
	}
	textOnly := textOnlyOperands(file)
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.IndexExpr:
			// Match os.Args[0] when os/exec is imported anywhere in the test package
			// (catching split-file helpers), unless it is only read as text.
			if pkgHasExecImport && !textOnly[node] {
				if sel, ok := node.X.(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok && osNames[id.Name] && sel.Sel.Name == "Args" {
						if lit, ok := node.Index.(*ast.BasicLit); ok && lit.Kind == token.INT && lit.Value == "0" {
							found = true
							return false
						}
					}
				}
			}
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkgIdent, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			// Match os.StartProcess / os.Executable / syscall.ForkExec
			if (osNames[pkgIdent.Name] && (sel.Sel.Name == "StartProcess" || sel.Sel.Name == "Executable")) ||
				(syscallNames[pkgIdent.Name] && sel.Sel.Name == "ForkExec") {
				found = true
				return false
			}
			// Match exec.Command("go", ...) or exec.CommandContext(ctx, "go", ...)
			if execNames[pkgIdent.Name] && (sel.Sel.Name == "Command" || sel.Sel.Name == "CommandContext") {
				cmdArgIdx := 0
				if sel.Sel.Name == "CommandContext" {
					cmdArgIdx = 1
				}
				if len(node.Args) > cmdArgIdx {
					if lit, ok := node.Args[cmdArgIdx].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if unq, err := strconv.Unquote(lit.Value); err == nil && unq == "go" {
							found = true
							return false
						}
					}
				}
			}
		}
		return true
	})
	return found
}

// textOnlyOperands returns the expressions of file that are used only for their
// text, so a program path among them is not executed: comparisons, assignment
// targets, messages of a test, and flag set names. Any other use, such as a
// variable, a struct field or an argument of an unknown function, may lead to
// exec.Command and is left out.
func textOnlyOperands(file *ast.File) map[ast.Expr]bool {
	flagNames := make(map[string]bool)
	testingNames := make(map[string]bool)
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		name := filepath.Base(path)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		switch {
		case path == "flag" || filepath.Base(path) == "pflag":
			flagNames[name] = true
		case path == "testing":
			testingNames[name] = true
		}
	}
	found := make(map[ast.Expr]bool)
	add := func(exprs ...ast.Expr) {
		for _, expr := range exprs {
			found[ast.Unparen(expr)] = true
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.EQL || node.Op == token.NEQ {
				add(node.X, node.Y)
			}
		case *ast.AssignStmt:
			if node.Tok == token.ASSIGN {
				add(node.Lhs...)
			}
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			receiver, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Log", "Logf", "Error", "Errorf", "Fatal", "Fatalf", "Skip", "Skipf":
				// Other receivers may run or return their text, as fmt.Errorf does.
				if isTestingValue(receiver, testingNames) {
					add(node.Args...)
				}
			case "NewFlagSet":
				if flagNames[receiver.Name] && len(node.Args) != 0 {
					add(node.Args[0])
				}
			}
		}
		return true
	})
	return found
}

// isTestingValue reports whether id is a parameter or variable declared in its
// file as *testing.T, *testing.B, *testing.F or testing.TB. testingNames are the
// names the file imports package testing under.
func isTestingValue(id *ast.Ident, testingNames map[string]bool) bool {
	if id.Obj == nil {
		return false
	}
	var declared ast.Expr
	switch decl := id.Obj.Decl.(type) {
	case *ast.Field:
		declared = decl.Type
	case *ast.ValueSpec:
		declared = decl.Type
	}
	star, pointer := declared.(*ast.StarExpr)
	if pointer {
		declared = star.X
	}
	sel, ok := declared.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || pkg.Obj != nil || !testingNames[pkg.Name] {
		return false
	}
	switch sel.Sel.Name {
	case "T", "B", "F":
		return pointer
	case "TB":
		return !pointer
	}
	return false
}
