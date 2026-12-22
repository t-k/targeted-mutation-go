package campaign

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/target"
	"golang.org/x/tools/go/packages"
)

func (s *session) testPatterns() []string {
	if len(s.resolvedTestPatterns) != 0 {
		return s.resolvedTestPatterns
	}
	if len(s.cfg.TestPatterns) != 0 {
		return s.cfg.TestPatterns
	}
	return s.cfg.Patterns
}

// listModuleDirs returns the directories of the main modules: the current
// module, or every go.work member.
func listModuleDirs(ctx context.Context, dir string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-json")
	cmd.Dir = dir
	cmd.Env = cleanEnv()
	outcome := configureProcess(cmd)
	out, err := outputWithCleanup(ctx, cmd, 0, outcome)
	if err != nil {
		return nil, fmt.Errorf("list main modules in %s: %w", dir, err)
	}
	var dirs []string
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var mod struct{ Dir string }
		if err := decoder.Decode(&mod); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode main modules in %s: %w", dir, err)
		}
		if mod.Dir != "" {
			dirs = append(dirs, mod.Dir)
		}
	}
	slices.Sort(dirs)
	return slices.Compact(dirs), nil
}

func moduleSearchDirs(ctx context.Context, dir string) []string {
	dirs, err := listModuleDirs(ctx, dir)
	if err != nil || len(dirs) == 0 {
		return []string{dir}
	}
	return dirs
}

type testPackageResolutionError struct {
	msg string
}

func (e *testPackageResolutionError) Error() string { return e.msg }

func resolveImporterTestPackages(ctx context.Context, cfg Config, targetPkgs []target.Package, overlay ...string) ([]target.Package, error) {
	if len(targetPkgs) == 0 && len(cfg.Patterns) != 0 {
		options := &packages.Config{Context: ctx, Dir: cfg.Dir, Mode: packages.NeedName | packages.NeedFiles}
		if cfg.Tags != "" {
			options.BuildFlags = []string{"-tags=" + cfg.Tags}
		}
		if len(overlay) != 0 {
			options.BuildFlags = append(options.BuildFlags, "-overlay="+overlay[0])
		}
		if loaded, err := packages.Load(options, cfg.Patterns...); err == nil {
			for _, pkg := range loaded {
				if pkg.PkgPath != "" {
					targetPkgs = append(targetPkgs, target.Package{Path: pkg.PkgPath, Dir: pkg.Dir, Name: pkg.Name})
				}
			}
		}
	}
	targetSet := make(map[string]bool, len(targetPkgs))
	for _, p := range targetPkgs {
		if p.Path != "" {
			targetSet[p.Path] = true
		}
	}
	type listedPkg struct {
		ImportPath   string
		Dir          string
		Name         string
		Imports      []string
		Deps         []string
		TestImports  []string
		XTestImports []string
		TestGoFiles  []string
		XTestGoFiles []string
		Error        *struct {
			Err string
		}
	}
	allPkgs := make(map[string]listedPkg)
	for _, searchDir := range moduleSearchDirs(ctx, cfg.Dir) {
		args := []string{"list", "-e", "-json"}
		if cfg.Tags != "" {
			args = append(args, "-tags="+cfg.Tags)
		}
		if len(overlay) != 0 {
			args = append(args, "-overlay="+overlay[0])
		}
		args = append(args, "./...")
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = searchDir
		cmd.Env = cleanEnv()
		outcome := configureProcess(cmd)
		out, err := outputWithCleanup(ctx, cmd, 0, outcome)
		if err != nil {
			return nil, fmt.Errorf("resolve importers in %s: %w", searchDir, err)
		}
		decoder := json.NewDecoder(bytes.NewReader(out))
		for {
			var pkg listedPkg
			if err := decoder.Decode(&pkg); err != nil {
				if !errors.Is(err, io.EOF) {
					return nil, fmt.Errorf("decode go list in %s: %w", searchDir, err)
				}
				break
			}
			if pkg.Error != nil && pkg.Error.Err != "" {
				return nil, &testPackageResolutionError{msg: fmt.Sprintf("resolve importers in %s: %s", searchDir, pkg.Error.Err)}
			}
			if pkg.ImportPath != "" {
				allPkgs[pkg.ImportPath] = pkg
			}
		}
	}
	dependsOnTarget := func(importPath string) bool {
		if targetSet[importPath] {
			return true
		}
		if p, ok := allPkgs[importPath]; ok {
			for _, d := range p.Deps {
				if targetSet[d] {
					return true
				}
			}
		}
		return false
	}
	var result []target.Package
	for _, pkg := range allPkgs {
		if len(pkg.TestGoFiles)+len(pkg.XTestGoFiles) == 0 {
			continue
		}
		matches := dependsOnTarget(pkg.ImportPath)
		if !matches {
			for _, imp := range slices.Concat(pkg.Imports, pkg.TestImports, pkg.XTestImports) {
				if dependsOnTarget(imp) {
					matches = true
					break
				}
			}
		}
		if matches {
			result = append(result, target.Package{Path: pkg.ImportPath, Dir: pkg.Dir, Name: pkg.Name})
		}
	}
	slices.SortFunc(result, func(a, b target.Package) int { return strings.Compare(a.Path, b.Path) })
	return result, nil
}

func resolveTestPackages(ctx context.Context, cfg Config, targetPkgs []target.Package, overlay ...string) ([]target.Package, []string, error) {
	hasImporters := false
	var explicit []string
	for _, pat := range cfg.TestPatterns {
		if pat == "importers" {
			hasImporters = true
		} else {
			explicit = append(explicit, pat)
		}
	}
	byPath := make(map[string]target.Package)
	if hasImporters {
		importers, err := resolveImporterTestPackages(ctx, cfg, targetPkgs, overlay...)
		if err != nil {
			return nil, nil, err
		}
		for _, pkg := range importers {
			byPath[pkg.Path] = pkg
		}
	}
	if len(explicit) != 0 {
		options := &packages.Config{Context: ctx, Dir: cfg.Dir, Mode: packages.NeedName | packages.NeedFiles}
		if cfg.Tags != "" {
			options.BuildFlags = []string{"-tags=" + cfg.Tags}
		}
		if len(overlay) != 0 {
			options.BuildFlags = append(options.BuildFlags, "-overlay="+overlay[0])
		}
		loaded, err := packages.Load(options, explicit...)
		if err != nil {
			return nil, nil, fmt.Errorf("load test packages: %w", err)
		}
		if len(loaded) == 0 {
			return nil, nil, &testPackageResolutionError{msg: fmt.Sprintf("no test packages match %s", strings.Join(explicit, " "))}
		}
		for _, pkg := range loaded {
			if len(pkg.Errors) != 0 {
				return nil, nil, &testPackageResolutionError{msg: fmt.Sprintf("load test package %s: %s", pkg.PkgPath, pkg.Errors[0])}
			}
			byPath[pkg.PkgPath] = target.Package{Path: pkg.PkgPath, Dir: pkg.Dir, Name: pkg.Name}
		}
	}
	if len(byPath) == 0 {
		if hasImporters {
			// Fall back to target packages so zero-test handling reports cleanly.
			patterns := make([]string, 0, len(targetPkgs))
			for _, p := range targetPkgs {
				patterns = append(patterns, p.Path)
			}
			return targetPkgs, patterns, nil
		}
		return nil, nil, &testPackageResolutionError{msg: fmt.Sprintf("no test packages match %s", strings.Join(cfg.TestPatterns, " "))}
	}
	result := make([]target.Package, 0, len(byPath))
	for _, pkg := range byPath {
		result = append(result, pkg)
	}
	slices.SortFunc(result, func(a, b target.Package) int { return strings.Compare(a.Path, b.Path) })
	var patterns []string
	if hasImporters {
		patterns = make([]string, 0, len(result))
		for _, pkg := range result {
			patterns = append(patterns, pkg.Path)
		}
	}
	return result, patterns, nil
}

func explicitScope(dir string, selectors []string) (target.Scope, error) {
	scope := make(target.Scope)
	for _, selector := range selectors {
		file := selector
		span := target.Span{Start: 1, End: math.MaxInt}
		hasLineRange := !strings.HasSuffix(selector, ".go")
		if hasLineRange {
			separator := strings.LastIndexByte(selector, ':')
			if separator < 0 {
				return nil, fmt.Errorf("invalid --lines %q: expected FILE, FILE:LINE, or FILE:FROM-TO", selector)
			}
			file = selector[:separator]
			first, last, ranged := strings.Cut(selector[separator+1:], "-")
			if !ranged {
				last = first
			}
			start, leftErr := strconv.Atoi(first)
			end, rightErr := strconv.Atoi(last)
			if leftErr != nil || rightErr != nil || start < 1 || end < start {
				return nil, fmt.Errorf("invalid line range in --lines %q", selector)
			}
			span = target.Span{Start: start, End: end}
		}
		if !isGoSource(file) {
			return nil, fmt.Errorf("--lines requires a production Go file: %q", file)
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		path, err := filepath.EvalSymlinks(file)
		if err != nil {
			return nil, fmt.Errorf("--lines %q: %w", selector, err)
		}
		if hasLineRange {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("--lines %q: %w", selector, err)
			}
			lineCount := countFileLines(data)
			if span.Start > lineCount || span.End > lineCount {
				return nil, fmt.Errorf("--lines %q: line %d exceeds file length (%d lines)", selector, max(span.Start, span.End), lineCount)
			}
		}
		scope[path] = append(scope[path], span)
	}
	return scope, nil
}

func countFileLines(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	lines := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		lines++
	}
	return lines
}

func intersectScope(a, b target.Scope) target.Scope {
	if a == nil {
		return b
	}
	aByCanon := make(map[string][]target.Span, len(a))
	for p, spans := range a {
		canon := canonicalScopePath(p)
		aByCanon[canon] = append(aByCanon[canon], spans...)
	}
	result := make(target.Scope)
	for path, spans := range b {
		for _, left := range aByCanon[canonicalScopePath(path)] {
			for _, right := range spans {
				from, to := max(left.Start, right.Start), min(left.End, right.End)
				if from <= to {
					result[path] = append(result[path], target.Span{Start: from, End: to})
				}
			}
		}
	}
	return result
}

func expandScopeForPackages(scope target.Scope, pkgs []target.Package) target.Scope {
	if scope == nil {
		return nil
	}
	var expanded target.Scope
	for _, pkg := range pkgs {
		for _, p := range pkg.Paths {
			if len(scope[p]) > 0 {
				continue
			}
			if canon := canonicalScopePath(p); canon != p && len(scope[canon]) > 0 {
				if expanded == nil {
					expanded = make(target.Scope, len(scope)+1)
					for k, v := range scope {
						expanded[k] = v
					}
				}
				expanded[p] = scope[canon]
			}
		}
	}
	if expanded != nil {
		return expanded
	}
	return scope
}

func isLiteralExcludePattern(dir, rawPattern string) (string, bool) {
	if dir == "" {
		return "", false
	}
	slashed := filepath.ToSlash(rawPattern)
	normalized := normalizeGlobPath(slashed)
	if strings.TrimSpace(normalized) == "" {
		return "", false
	}
	candidate := filepath.Join(dir, filepath.FromSlash(normalized))
	info, err := os.Stat(candidate)
	if err != nil || info.IsDir() {
		return "", false
	}
	return normalized, true
}

func hasNestedLiteralFile(dir, baseName string) bool {
	if dir == "" || baseName == "" {
		return false
	}
	root := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		root = resolved
	}
	found := false
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (name == ".git" || name == "vendor" || name == "node_modules" || name == ".worktree" || name == ".worktrees") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == baseName {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func validateExcludeFilePatterns(dir string, patterns []string) error {
	return validateGlobPatterns("--exclude-file", dir, patterns)
}

// validateGlobPatterns rejects empty and malformed patterns given to flag. A
// malformed pattern that names an existing file is a literal, not a glob.
func validateGlobPatterns(flag, dir string, patterns []string) error {
	for _, raw := range patterns {
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("invalid %s %q: %w", flag, raw, errEmptyPattern)
		}
		if _, ok := isLiteralExcludePattern(dir, raw); ok {
			continue
		}
		if _, err := matchFileGlob(raw, "a.go"); err != nil {
			slashed := filepath.ToSlash(raw)
			if !strings.Contains(slashed, "/") && hasNestedLiteralFile(dir, normalizeGlobPath(slashed)) {
				continue
			}
			return fmt.Errorf("invalid %s %q: %w", flag, raw, err)
		}
	}
	return nil
}

// warnUnmatchedExcludeFiles names the --exclude-file patterns that exclude
// nothing in the selected packages, which usually means a typo.
func (s *session) warnUnmatchedExcludeFiles() {
	if s.cfg.Warn == nil || len(s.cfg.ExcludeFiles) == 0 {
		return
	}
	var files []string
	for _, pkg := range s.packages {
		for _, file := range pkg.Paths {
			files = append(files, s.rel(file))
		}
	}
	for _, pattern := range s.cfg.ExcludeFiles {
		if !slices.ContainsFunc(files, func(file string) bool {
			return matchesExcludeFiles(s.cfg.Dir, []string{pattern}, file)
		}) {
			fmt.Fprintf(s.cfg.Warn, "warning: --exclude-file %q matched none of the %d Go file(s) in the selected packages; check the pattern\n", pattern, len(files))
		}
	}
}

func (s *session) isExcludedFile(relPath string) bool {
	return matchesExcludeFiles(s.cfg.Dir, s.cfg.ExcludeFiles, relPath)
}

func matchesExcludeFiles(dir string, patterns []string, relPath string) bool {
	if len(patterns) == 0 {
		return false
	}
	normalized := normalizeGlobPath(relPath)
	for _, pattern := range patterns {
		slashed := filepath.ToSlash(pattern)
		hasSlash := strings.Contains(slashed, "/")
		if hasSlash {
			if literal, ok := isLiteralExcludePattern(dir, pattern); ok {
				if normalized == literal {
					return true
				}
				continue
			}
		} else {
			basePattern := normalizeGlobPath(slashed)
			if path.Base(normalized) == basePattern {
				return true
			}
			if _, ok := isLiteralExcludePattern(dir, pattern); ok {
				continue
			}
			if dir != "" && basePattern != "" {
				sibling := filepath.Join(dir, filepath.FromSlash(path.Dir(normalized)), basePattern)
				if info, err := os.Stat(sibling); err == nil && !info.IsDir() {
					// A literal file with this exact basename exists in the same directory;
					// do not treat the pattern as a glob matching sibling files.
					continue
				}
			}
		}
		if matched, err := matchFileGlob(pattern, normalized); err == nil && matched {
			return true
		}
	}
	return false
}

func canonicalScopePath(p string) string {
	if p == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
}

func relScopePath(dir, filePath string) string {
	if dir != "" {
		if rel, err := filepath.Rel(dir, filePath); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(filePath)
}

func isGeneratedGoFile(filePath string) bool {
	fset := token.NewFileSet()
	syntax, err := parser.ParseFile(fset, filePath, nil, parser.PackageClauseOnly|parser.ParseComments)
	if err != nil {
		return false
	}
	return ast.IsGenerated(syntax)
}

func validateExplicitScopeMatches(cfg Config, selected target.Scope, pkgs []target.Package, reversions map[string][]target.Replacement) error {
	if len(selected) == 0 {
		return nil
	}
	pkgGoFiles := make(map[string][]string)
	pkgDirs := make(map[string]bool)
	for _, pkg := range pkgs {
		if pkg.Dir != "" {
			pkgDirs[canonicalScopePath(pkg.Dir)] = true
		}
		for _, p := range pkg.Paths {
			canon := canonicalScopePath(p)
			pkgGoFiles[canon] = append(pkgGoFiles[canon], p)
		}
	}
	revertFiles := make(map[string]bool)
	for _, pkg := range pkgs {
		for _, entry := range reversions[pkg.Dir] {
			if entry.Path != "" && slices.Contains(pkg.Paths, entry.Path) && !matchesExcludeFiles(cfg.Dir, cfg.ExcludeFiles, relScopePath(cfg.Dir, entry.Path)) {
				revertFiles[canonicalScopePath(entry.Path)] = true
			}
		}
	}
	files := make([]string, 0, len(selected))
	for filePath := range selected {
		files = append(files, filePath)
	}
	slices.Sort(files)
	for _, filePath := range files {
		display := relScopePath(cfg.Dir, filePath)
		canon := canonicalScopePath(filePath)
		if discoveredPaths, ok := pkgGoFiles[canon]; ok {
			if !cfg.IncludeGenerated && !revertFiles[canon] && isGeneratedGoFile(filePath) {
				return fmt.Errorf("--lines %q: generated file is skipped by default (pass --include-generated to include it)", display)
			}
			allExcluded := true
			var excludedSample string
			for _, dp := range discoveredPaths {
				discoveredRel := relScopePath(cfg.Dir, dp)
				if !matchesExcludeFiles(cfg.Dir, cfg.ExcludeFiles, discoveredRel) {
					allExcluded = false
					break
				}
				if excludedSample == "" {
					excludedSample = discoveredRel
				}
			}
			if allExcluded {
				return fmt.Errorf("--lines %q: file is excluded by --exclude-file", excludedSample)
			}
			continue
		}
		base := filepath.Base(filePath)
		if strings.HasPrefix(base, "_") || strings.HasPrefix(base, ".") {
			return fmt.Errorf("--lines %q: file is ignored by Go tooling (leading '_' or '.')", display)
		}
		if pkgDirs[canonicalScopePath(filepath.Dir(filePath))] {
			return fmt.Errorf("--lines %q: file was not loaded in the current build (check --tags, GOOS/GOARCH, or build constraints)", display)
		}
		return fmt.Errorf("--lines %q: file does not match any target package (%s)", display, strings.Join(cfg.Patterns, " "))
	}
	return nil
}

func normalizeGlobPath(p string) string {
	p = filepath.ToSlash(p)
	for strings.HasPrefix(p, "./") {
		p = p[2:]
	}
	return p
}

var errEmptyPattern = errors.New("pattern must not be empty")

// matchFileGlob matches a slash-normalized --dir-relative path against pattern.
// Patterns without '/' match against the file's basename; patterns containing '/'
// (including leading './') match the full --dir-relative path with '**' path segments
// matching zero or more directories.
func matchFileGlob(rawPattern, relPath string) (bool, error) {
	if strings.TrimSpace(rawPattern) == "" {
		return false, errEmptyPattern
	}
	slashed := filepath.ToSlash(rawPattern)
	hasSlash := strings.Contains(slashed, "/")
	pattern := normalizeGlobPath(slashed)
	if strings.TrimSpace(pattern) == "" {
		return false, errEmptyPattern
	}
	relPath = normalizeGlobPath(relPath)
	if !hasSlash {
		matched, err := path.Match(pattern, path.Base(relPath))
		if err != nil {
			return false, err
		}
		return matched, nil
	}
	patSegs := strings.Split(pattern, "/")
	for _, seg := range patSegs {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil {
			return false, err
		}
	}
	pathSegs := strings.Split(relPath, "/")
	// Bottom-up DP over segments prevents exponential backtracking with multiple '**'.
	m, n := len(patSegs), len(pathSegs)
	dp := make([]bool, n+1)
	dp[0] = true
	for i := 1; i <= m; i++ {
		next := make([]bool, n+1)
		seg := patSegs[i-1]
		if seg == "**" {
			next[0] = dp[0]
			for j := 1; j <= n; j++ {
				next[j] = dp[j] || next[j-1]
			}
		} else {
			for j := 1; j <= n; j++ {
				if dp[j-1] {
					if ok, _ := path.Match(seg, pathSegs[j-1]); ok {
						next[j] = true
					}
				}
			}
		}
		dp = next
	}
	return dp[n], nil
}
