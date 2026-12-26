package target

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"go/version"
	"math"
	mathbits "math/bits"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"golang.org/x/tools/go/packages"
)

type Span struct{ Start, End int }

type Scope map[string][]Span

func (scope Scope) Contains(file string, start, end int) bool {
	if scope == nil {
		return true
	}
	for _, span := range scope[file] {
		if span.Start <= end && start <= span.End {
			return true
		}
	}
	return false
}

type Package struct {
	Path, Dir, Name, Prefix string
	// Module is the path of the module that contains the package.
	Module string
	// ProbeSkippedGoVersion is the go directive that rules out probes, and
	// ProbeSkippedSites holds, per file, the lines of the comparison sites the
	// default mode would have observed without it.
	ProbeSkippedGoVersion string
	ProbeSkippedSites     map[string][]Span
	Files                 []*File
	Paths                 []string
	ScannedFiles          []string
}

// AutoSuppressedEdit records a mutation automatically skipped as statically equivalent.
type AutoSuppressedEdit struct {
	File         string
	Line         int
	Column       int
	Rule         string
	Category     string
	Mutation     string
	PkgQualifier string
	Reason       string
}

// IgnoreEntry preserves the origin comment line and selectors of a single tmt:ignore
// comment even when multiple consecutive comments target the same code line.
type IgnoreEntry struct {
	CommentLine int
	All         bool
	Rules       map[string]bool
}

type File struct {
	Path           string
	Data           []byte
	Sites          []*Site
	Funcs          []FuncSpan
	Edits          []Edit
	AutoSuppressed []AutoSuppressedEdit
	Owners         []Declaration
	Ignored        map[int]IgnoreDirective
}

// IgnoreDirective describes an inline tmt:ignore suppression for a single line.
type IgnoreDirective struct {
	All         bool
	Rules       map[string]bool
	Reason      string
	CommentLine int
	Entries     []IgnoreEntry
}

// Matches reports whether this directive suppresses a finding with the given rule and optional category.
func (d IgnoreDirective) Matches(rule, category string) bool {
	return d.MatchesFinding(rule, category, "", 0)
}

// MatchesFinding reports whether this directive suppresses a finding with the given
// rule, optional category, mutation text, and 1-based column.
func (d IgnoreDirective) MatchesFinding(rule, category, mutation string, column int) bool {
	return d.MatchesFindingWithPkg(rule, category, mutation, "", column)
}

// MatchesFindingWithPkg reports whether this directive suppresses a finding with the given
// rule, optional category, mutation text, optional package qualifier (e.g. "math", "strings"),
// and 1-based column.
func (d IgnoreDirective) MatchesFindingWithPkg(rule, category, mutation, pkgQualifier string, column int) bool {
	matchedAll, specs := d.MatchedSpecsWithPkg(rule, category, mutation, pkgQualifier, column)
	return matchedAll || len(specs) > 0
}

// MatchedSpecs returns whether d.All matched and all specific bracket selectors that matched.
func (d IgnoreDirective) MatchedSpecs(rule, category, mutation string, column int) (bool, []string) {
	return d.MatchedSpecsWithPkg(rule, category, mutation, "", column)
}

// MatchedSpecsWithPkg returns whether d.All matched and all specific bracket selectors that matched.
func (d IgnoreDirective) MatchedSpecsWithPkg(rule, category, mutation, pkgQualifier string, column int) (bool, []string) {
	var matched []string
	for spec := range d.Rules {
		if MatchesIgnoreSelectorWithPkg(spec, rule, category, mutation, pkgQualifier, column) {
			matched = append(matched, spec)
		}
	}
	return d.All, matched
}

// MatchesIgnoreSelector reports whether a single selector inside tmt:ignore[...] matches a finding.
func MatchesIgnoreSelector(spec, rule, category, mutation string, column int) bool {
	return MatchesIgnoreSelectorWithPkg(spec, rule, category, mutation, "", column)
}

// MatchesIgnoreSelectorWithPkg reports whether a single selector matches a finding,
// enforcing package-name agreement when the qualifier uses pkg.Ident form.
func MatchesIgnoreSelectorWithPkg(spec, rule, category, mutation, pkgQualifier string, column int) bool {
	selRule, selCol, selQual, ok := ParseIgnoreSelector(spec)
	if !ok {
		return false
	}
	if selRule != "" {
		if rule == "" {
			if selRule != "unreached" {
				return false
			}
		} else if selRule != rule {
			return false
		}
	}
	if selCol > 0 && column != selCol {
		return false
	}
	if selQual != "" {
		trimmedMut := strings.TrimSpace(mutation)
		if category != selQual && trimmedMut != selQual && !matchesMutationAlias(rule, trimmedMut, pkgQualifier, selQual) {
			return false
		}
	}
	return true
}

func matchesMutationAlias(rule, mutation, pkgQualifier, qualifier string) bool {
	if mutation == "" || qualifier == "" {
		return false
	}
	// Package-qualified function alias: e.g. math.Ceil -> Ceil, strings.Contains -> Contains.
	// Require exact package qualifier agreement so strings.Contains does not match bytes.Contains.
	if dot := strings.LastIndexByte(qualifier, '.'); dot > 0 && dot < len(qualifier)-1 {
		pkgPart := qualifier[:dot]
		identPart := qualifier[dot+1:]
		if isSimpleIdent(pkgPart) && isSimpleIdent(identPart) && identPart == mutation {
			if pkgQualifier != "" {
				return pkgPart == pkgQualifier
			}
			// rounding-mode is exclusively from package math.
			return rule == "rounding-mode" && pkgPart == "math"
		}
	}
	// Token-exact Go expression match (tolerates whitespace differences without crossing operator boundaries).
	return goTokensEqual(mutation, qualifier)
}

func isSimpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

type scannedToken struct {
	tok token.Token
	lit string
}

func scanGoTokens(src string) ([]scannedToken, bool) {
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	hasErr := false
	s.Init(file, []byte(src), func(_ token.Position, _ string) { hasErr = true }, 0)
	var out []scannedToken
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.ILLEGAL || tok == token.COMMENT {
			return nil, false
		}
		// Ignore auto-inserted trailing semicolons from Go scanner.
		if tok == token.SEMICOLON && lit == "\n" {
			continue
		}
		out = append(out, scannedToken{tok: tok, lit: lit})
	}
	if hasErr || len(out) == 0 {
		return nil, false
	}
	return out, true
}

func goTokensEqual(a, b string) bool {
	ta, okA := scanGoTokens(a)
	if !okA {
		return false
	}
	tb, okB := scanGoTokens(b)
	if !okB || len(ta) != len(tb) {
		return false
	}
	for i := range ta {
		if ta[i] != tb[i] {
			return false
		}
	}
	return true
}

// FormatIgnoreSelector formats a copy-pasteable selector such as rule@col:mutation.
func FormatIgnoreSelector(rule string, col int, mutation string) string {
	var b strings.Builder
	b.WriteString(rule)
	if col > 0 {
		fmt.Fprintf(&b, "@%d", col)
	}
	mut := strings.TrimSpace(mutation)
	if mut != "" && !strings.ContainsAny(mut, "[]\n\r,") && len(mut) <= 48 {
		b.WriteByte(':')
		b.WriteString(mut)
	}
	return b.String()
}

// ParseIgnoreSelector parses a single selector inside tmt:ignore[...].
func ParseIgnoreSelector(spec string) (rule string, col int, qualifier string, ok bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", 0, "", false
	}
	head, qual, hasQual := strings.Cut(spec, ":")
	if hasQual {
		qualifier = strings.TrimSpace(qual)
		if qualifier == "" {
			return "", 0, "", false
		}
	}
	if r, colStr, hasCol := strings.Cut(head, "@"); hasCol {
		rule = strings.TrimSpace(r)
		n, err := strconv.Atoi(strings.TrimSpace(colStr))
		if err != nil || n <= 0 {
			return "", 0, "", false
		}
		col = n
	} else {
		rule = strings.TrimSpace(head)
	}
	if rule == "" && col == 0 {
		return "", 0, "", false
	}
	return rule, col, qualifier, true
}

type Declaration struct {
	Start, End int
	Name       string
}

type Site struct {
	WantMask                uint64
	ID                      int
	File                    string
	Line, Column            int
	StartLine, EndLine      int
	Start, End, OperatorAt  int
	LeftStart, LeftEnd      int
	RightStart, RightEnd    int
	LiteralAt               int
	Left, Right, Expression string
	Op                      analysis.Operator
	Domain                  *analysis.Domain
	Callable                string
	Arguments               []string
	InputArgument           int
	// WitnessBlocker says why Callable is empty for a comparison with a
	// constant integer: what keeps a direct call from choosing the operand.
	WitnessBlocker          string
	Reversed, String        bool
	Float, Margin           bool
	Duration                bool
	DurationDefaultFallback bool
	HTTPClientStatusCode    bool
	Arith                   bool
	Bool                    bool
	Logic                   bool
	Shift                   bool
	UntypedShift            bool
	Assign                  bool
	IncDec                  bool
	// Number marks Arith and Assign sites whose type may be a float.
	Number bool
	// Wrap marks a site whose rewrite is WrapBefore, the rewritten span from
	// LeftStart to LeftEnd, and WrapAfter. Both can hold probeName and probeSite.
	Wrap                  bool
	WrapBefore, WrapAfter string
	ArithOp               uint64
	CanDropOperands       bool
	CanDropLeft           bool
	CanDropRight          bool
	Pure                  bool
	PureLeft              bool
	PureRight             bool
}

func (s *Site) IsSchemata() bool {
	return s != nil && (s.Arith || s.Bool || s.Logic || s.Shift || s.Assign || s.Wrap)
}

type Edit struct {
	File                string
	Line, Column        int
	StartLine, EndLine  int
	Start, End          int
	Before, After, Kind string
	Category            string
	PkgQualifier        string
	MissingReturn       bool
	BodyTypeError       bool
	Site                *Site
	Operator            analysis.Operator
	Pivot               uint64
	Shift               int
	ArithOp             uint64
}

// Discovery selects what Discover looks for. Without a flag it finds only the
// comparisons that the probes judge.
type Discovery struct {
	// Targeted adds the edits of the default profile beyond comparisons.
	// Full and SourceOnly contain them already.
	Targeted                           bool
	Full, SourceOnly, IncludeGenerated bool
	// GOAMD64 is the setting that go env reports, which os.Getenv lacks after
	// go env -w. If it is empty on amd64, floats get no arithmetic probes.
	GOAMD64 string
}

// probesEdits reports whether edits can use probes, which needs their sites.
func (d Discovery) probesEdits() bool { return d.Full || d.Targeted }

// fusesFloats reports whether the compiler may fuse x*y + z into one operation
// with one rounding. A probe call between the two operations would change the
// result. It does not matter whether the package has both: a mutant can turn a
// division into the product, and inlining can bring in the other half.
func fusesFloats(goarch, goamd64 string) bool {
	switch goarch {
	case "arm64", "loong64", "ppc64", "ppc64le", "riscv64", "s390x":
		return true
	case "amd64":
		return goamd64 != "v1" && goamd64 != "v2"
	}
	return false
}

func Discover(ctx context.Context, dir string, patterns []string, tags string, scope Scope, options Discovery) ([]Package, error) {
	var contents sync.Map
	cfg := &packages.Config{
		ParseFile: func(fset *token.FileSet, path string, data []byte) (*ast.File, error) {
			contents.Store(path, data)
			return parser.ParseFile(fset, path, data, parser.ParseComments|parser.SkipObjectResolution)
		},
		Context: ctx,
		Dir:     dir,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo |
			packages.NeedTypesSizes | packages.NeedModule,
	}
	if tags != "" {
		cfg.BuildFlags = []string{"-tags=" + tags}
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("load Go packages: %w", err)
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("no Go packages match %s", strings.Join(patterns, " "))
	}
	slices.SortFunc(pkgs, func(a, b *packages.Package) int { return strings.Compare(a.PkgPath, b.PkgPath) })
	if scope != nil {
		var resolvedScope Scope
		for _, pkg := range pkgs {
			for _, p := range pkg.GoFiles {
				if len(scope[p]) > 0 {
					continue
				}
				if realPath, err := filepath.EvalSymlinks(p); err == nil && realPath != p && len(scope[realPath]) > 0 {
					if resolvedScope == nil {
						resolvedScope = make(Scope, len(scope)+1)
						for k, v := range scope {
							resolvedScope[k] = v
						}
					}
					resolvedScope[p] = scope[realPath]
				}
			}
		}
		if resolvedScope != nil {
			scope = resolvedScope
		}
	}
	var results []Package
	for _, pkg := range pkgs {
		cgoWithoutTypes := false
		if len(pkg.Errors) != 0 {
			cgoWithoutTypes = slices.ContainsFunc(pkg.Errors, func(issue packages.Error) bool {
				return issue.Kind == packages.TypeError && strings.Contains(issue.Msg, "could not import C (no metadata for C)")
			})
			if !cgoWithoutTypes || slices.ContainsFunc(pkg.Errors, func(issue packages.Error) bool {
				return issue.Kind != packages.TypeError
			}) {
				return nil, fmt.Errorf("load %s: %s", pkg.PkgPath, pkg.Errors[0])
			}
		}
		if len(pkg.GoFiles) == 0 {
			if pkg.Dir != "" {
				results = append(results, Package{Path: pkg.PkgPath, Dir: pkg.Dir, Name: pkg.Name})
			}
			continue
		}
		p := Package{Path: pkg.PkgPath, Name: pkg.Name, Dir: pkg.Dir, Paths: pkg.GoFiles}
		hash := sha256.Sum256([]byte(pkg.PkgPath))
		p.Prefix = fmt.Sprintf("tmtGo%x", hash[:6])
		if pkg.Module != nil {
			if !pkg.Module.Main {
				return nil, fmt.Errorf("package %s is outside the main module or workspace", pkg.PkgPath)
			}
			p.Module = pkg.Module.Path
		}
		_, probeOrderOK := syntheticProbeFileName(p.Prefix, p.Paths)
		testDecls := samePackageTestDecls(pkg.Dir, pkg.Name)
		oldGoVersion := pkg.Module != nil && pkg.Module.GoVersion != "" && !versionSupportsProbes(pkg.Module.GoVersion)
		if !options.SourceOnly && oldGoVersion {
			p.ProbeSkippedGoVersion = pkg.Module.GoVersion
		}
		instrumentable := !options.SourceOnly && !cgoWithoutTypes && probeOrderOK &&
			runtimeNamesAvailable(pkg.Types.Scope(), testDecls)
		portable := instrumentable && !oldGoVersion
		floatProbes := !fusesFloats(runtime.GOARCH, options.GOAMD64)
		slices.SortFunc(pkg.Syntax, func(a, b *ast.File) int {
			return strings.Compare(pkg.Fset.PositionFor(a.Pos(), false).Filename, pkg.Fset.PositionFor(b.Pos(), false).Filename)
		})
		typed := make(map[string]bool)
		for _, syntax := range pkg.Syntax {
			astFile := pkg.Fset.File(syntax.Pos())
			path := astFile.Name()
			if !slices.Contains(pkg.GoFiles, path) {
				continue
			}
			typed[path] = true
			if !options.IncludeGenerated && ast.IsGenerated(syntax) {
				continue
			}
			p.ScannedFiles = append(p.ScannedFiles, path)
			snapshot, ok := contents.Load(path)
			if !ok {
				return nil, fmt.Errorf("missing parsed source for %s", path)
			}
			data := snapshot.([]byte)
			file := &File{
				Path:    path,
				Data:    data,
				Owners:  declarationOwners(syntax, astFile, data),
				Ignored: ParseIgnoreComments(pkg.Fset, syntax, data),
			}
			if portable {
				findSites(file, syntax, astFile, pkg, scope, options.probesEdits(), floatProbes, testDecls)
			} else if instrumentable && !options.Full {
				counted := *file
				findSites(&counted, syntax, astFile, pkg, scope, options.Targeted, floatProbes, testDecls)
				if options.Targeted {
					discoverTargetedEdits(&counted, syntax, astFile, pkg, scope, true, testDecls)
					counted.Sites = counted.referencedSites()
				}
				if len(counted.Sites) != 0 {
					if p.ProbeSkippedSites == nil {
						p.ProbeSkippedSites = make(map[string][]Span)
					}
					for _, site := range counted.Sites {
						p.ProbeSkippedSites[path] = append(p.ProbeSkippedSites[path], Span{Start: site.StartLine, End: site.EndLine})
					}
				}
			}
			if options.Full || options.SourceOnly {
				discoverSourceEdits(file, syntax, astFile, pkg, scope, cgoWithoutTypes, portable, !options.SourceOnly, testDecls)
			} else if options.Targeted && !cgoWithoutTypes && !oldGoVersion {
				discoverTargetedEdits(file, syntax, astFile, pkg, scope, portable, testDecls)
				file.Sites = file.referencedSites()
			}
			if len(file.Sites) > 0 {
				file.collectFuncs(syntax, astFile, pkg.TypesInfo)
			}
			if len(file.Sites)+len(file.Edits) > 0 {
				p.Files = append(p.Files, file)
			}
		}
		for _, path := range pkg.GoFiles {
			data, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", path, err)
			}
			if !typed[path] && (options.Full || options.SourceOnly) {
				fset := token.NewFileSet()
				syntax, err := parser.ParseFile(fset, path, data, parser.ParseComments|parser.SkipObjectResolution)
				if err != nil {
					return nil, fmt.Errorf("parse original source %s: %w", path, err)
				}
				if options.IncludeGenerated || !ast.IsGenerated(syntax) {
					file := &File{
						Path:    path,
						Data:    data,
						Owners:  declarationOwners(syntax, fset.File(syntax.Pos()), data),
						Ignored: ParseIgnoreComments(fset, syntax, data),
					}
					discoverSourceEdits(file, syntax, fset.File(syntax.Pos()), pkg, scope, true, false, false, testDecls)
					if len(file.Edits) > 0 {
						p.Files = append(p.Files, file)
					}
				}
			}
			for bytes.Contains(data, []byte(p.Prefix)) {
				p.Prefix += "X"
			}
		}
		results = append(results, p)
	}
	return results, nil
}

func declarationOwners(tree *ast.File, positions *token.File, data []byte) []Declaration {
	var owners []Declaration
	for _, decl := range tree.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := fn.Name.Name
		if fn.Recv != nil && len(fn.Recv.List) != 0 {
			typ := fn.Recv.List[0].Type
			receiver := data[positions.Offset(typ.Pos()):positions.Offset(typ.End())]
			name = strings.Join(strings.Fields(string(receiver)), "") + "." + name
		}
		owners = append(owners, Declaration{
			Start: positions.PositionFor(fn.Pos(), false).Line,
			End:   positions.PositionFor(fn.End()-1, false).Line,
			Name:  name,
		})
	}
	return owners
}

// versionSupportsProbes は go.mod の go directive（"go" 接頭辞なし）がプローブの runtime（Go 1.18 以上）を許すかを返す。
// 解釈できない値はプローブを作らない側に倒す。
func versionSupportsProbes(v string) bool {
	// go 1.18rc1 のようなプレリリースも言語バージョンとしては 1.18 なので、言語バージョンに丸めて比べる。
	lang := version.Lang("go" + v)
	if lang == "" {
		return false
	}
	return version.Compare(lang, "go1.18") >= 0
}

// referencedSites returns the comparison sites and the sites that an edit uses.
// Other sites would only slow down the instrumented tests.
func (f *File) referencedSites() []*Site {
	used := make(map[*Site]bool)
	for i := range f.Edits {
		used[f.Edits[i].Site] = true
	}
	return slices.DeleteFunc(slices.Clone(f.Sites), func(site *Site) bool {
		return (site.IsSchemata() || site.String) && !used[site]
	})
}

func findSites(file *File, tree *ast.File, positions *token.File, pkg *packages.Package, scope Scope, full, floats bool, testDecls map[string]bool) {
	text := func(node ast.Node) string {
		return string(file.Data[positions.Offset(node.Pos()):positions.Offset(node.End())])
	}
	stringsOK := full && pkg.Types.Scope().Lookup("string") == nil && !testDecls["string"]
	for _, decl := range tree.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || hasCompilerDirective(fn) {
			continue
		}
		findFunctionSites(file, fn, positions, pkg, scope, full, floats, stringsOK, text)
	}
}

func findFunctionSites(file *File, fn *ast.FuncDecl, positions *token.File, pkg *packages.Package, scope Scope, full, floats, stringsOK bool, text func(ast.Node) string) {
	var stack []ast.Node
	order := &evalOrder{fn: fn, info: pkg.TypesInfo}
	safety := make(map[ast.Stmt]bool)
	localReads := countLocalReads(fn, pkg.TypesInfo)
	covered := make(map[Span]bool)
	canDrop := func(expr ast.Expr) bool {
		return canDropWithoutCompileError(expr, localReads, pkg.TypesInfo)
	}
	addSite := func(site *Site) bool {
		span := Span{Start: site.Start, End: site.End}
		if covered[span] {
			return false
		}
		covered[span] = true
		file.Sites = append(file.Sites, site)
		return true
	}
	addBoolCondSite := func(expr ast.Expr, stmt ast.Stmt) {
		// stack does not hold stmt yet, because its visit is not over.
		if !full || expr == nil {
			return
		}
		cond := ast.Unparen(expr)
		if pkg.TypesInfo.Types[cond].Value != nil {
			return
		}
		switch c := cond.(type) {
		case *ast.BinaryExpr:
			if operator(c.Op) != 0 || c.Op == token.LAND || c.Op == token.LOR {
				return
			}
		case *ast.UnaryExpr:
			if c.Op == token.NOT {
				return
			}
		}
		if !isPlainBool(pkg.TypesInfo.TypeOf(cond)) ||
			!safeEvaluation(stmt, pkg.TypesInfo) && !order.allows(cond, append(slices.Clone(stack), stmt)) {
			return
		}
		start := positions.PositionFor(cond.Pos(), false)
		end := positions.PositionFor(cond.End()-1, false)
		if !scope.Contains(file.Path, start.Line, end.Line) {
			return
		}
		pure := noPanicExpr(cond, pkg.TypesInfo)
		addSite(&Site{
			File: file.Path, Line: start.Line, Column: start.Column,
			StartLine: start.Line, EndLine: end.Line,
			Start: start.Offset, End: positions.Offset(cond.End()), OperatorAt: start.Offset,
			Expression: text(cond), Bool: true,
			Pure:            pure,
			CanDropOperands: pure && canDrop(cond),
		})
	}
	// The rewrite of && and || is one again, so it is evaluated when the
	// original would be, whatever follows it.
	selfContained := func(expr ast.Expr) bool {
		_, ok := evaluationRoot(expr, stack)
		return ok
	}
	inOrder := func(expr ast.Expr) bool {
		return !isMapKey(expr, stack) && order.allows(expr, stack)
	}
	ast.Inspect(fn.Body, func(node ast.Node) (visit bool) {
		if node == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		defer func() {
			if visit {
				stack = append(stack, node)
			}
		}()
		if expr, ok := node.(ast.Expr); ok && pkg.TypesInfo.Types[expr].Value != nil {
			if full {
				if ident, ok := expr.(*ast.Ident); ok && (ident.Name == "true" || ident.Name == "false") &&
					pkg.TypesInfo.Uses[ident] == types.Universe.Lookup(ident.Name) &&
					types.Identical(pkg.TypesInfo.TypeOf(ident), types.Typ[types.Bool]) &&
					(safeStatement(stack, pkg.TypesInfo, safety) || inOrder(ident)) && !inCaseOrKey(ident, stack) &&
					!inConstDecl(stack) {
					pos := positions.PositionFor(ident.Pos(), false)
					end := positions.PositionFor(ident.End()-1, false)
					if scope.Contains(file.Path, pos.Line, end.Line) {
						addSite(&Site{
							File: file.Path, Line: pos.Line, Column: pos.Column,
							StartLine: pos.Line, EndLine: end.Line,
							Start: pos.Offset, End: positions.Offset(ident.End()), OperatorAt: pos.Offset,
							Expression: text(ident), Bool: true, Pure: true, CanDropOperands: true,
						})
					}
				}
			}
			return false
		}
		switch expr := node.(type) {
		case *ast.IfStmt:
			addBoolCondSite(expr.Cond, expr)
		case *ast.ForStmt:
			addBoolCondSite(expr.Cond, expr)
		case *ast.ReturnStmt:
			if full {
				for _, res := range expr.Results {
					addBoolCondSite(res, expr)
				}
			}
		case *ast.IncDecStmt:
			if full && safeEvaluation(expr, pkg.TypesInfo) && validOperand(expr.X, pkg.TypesInfo) &&
				isAddressableInteger(expr.X, pkg.TypesInfo) {
				pos := positions.PositionFor(expr.TokPos, false)
				start := positions.PositionFor(expr.Pos(), false)
				end := positions.PositionFor(expr.End()-1, false)
				if scope.Contains(file.Path, start.Line, end.Line) {
					op := uint64(1)
					if expr.Tok == token.DEC {
						op = 2
					}
					addSite(&Site{
						File: file.Path, Line: pos.Line, Column: pos.Column,
						StartLine: start.Line, EndLine: end.Line,
						Start: start.Offset, End: positions.Offset(expr.End()), OperatorAt: pos.Offset,
						LeftStart: positions.Offset(expr.X.Pos()), LeftEnd: positions.Offset(expr.X.End()),
						Left: text(expr.X), Expression: text(expr),
						Assign: true, IncDec: true, ArithOp: op,
					})
					return true
				}
			}
		case *ast.AssignStmt:
			if full && len(expr.Lhs) == 1 && len(expr.Rhs) == 1 {
				inOrder := safeEvaluation(expr, pkg.TypesInfo) &&
					validOperand(expr.Lhs[0], pkg.TypesInfo) && validOperand(expr.Rhs[0], pkg.TypesInfo) ||
					order.fixedAddress(expr.Lhs[0])
				if code := compoundArithCode(expr.Tok); code != 0 && inOrder &&
					makeCompoundAssignSite(expr.Lhs[0], expr.Rhs[0], pkg.TypesInfo, floats) {
					pos := positions.PositionFor(expr.TokPos, false)
					start := positions.PositionFor(expr.Pos(), false)
					end := positions.PositionFor(expr.End()-1, false)
					if scope.Contains(file.Path, start.Line, end.Line) {
						addSite(&Site{
							File: file.Path, Line: pos.Line, Column: pos.Column,
							StartLine: start.Line, EndLine: end.Line,
							Start: start.Offset, End: positions.Offset(expr.End()), OperatorAt: pos.Offset,
							LeftStart: positions.Offset(expr.Lhs[0].Pos()), LeftEnd: positions.Offset(expr.Lhs[0].End()),
							RightStart: positions.Offset(expr.Rhs[0].Pos()), RightEnd: positions.Offset(expr.Rhs[0].End()),
							Left: text(expr.Lhs[0]), Right: text(expr.Rhs[0]), Expression: text(expr),
							Assign: true, ArithOp: code, Number: !hasIntegerType(pkg.TypesInfo.TypeOf(expr.Lhs[0])),
						})
					}
				}
			}
		case *ast.UnaryExpr:
			if full && expr.Op == token.NOT &&
				isPlainBool(pkg.TypesInfo.TypeOf(expr)) &&
				(safeStatement(stack, pkg.TypesInfo, safety) && !inCaseOrKey(expr, stack) || inOrder(expr)) {
				pos := positions.PositionFor(expr.OpPos, false)
				start := positions.PositionFor(expr.Pos(), false)
				end := positions.PositionFor(expr.End()-1, false)
				if scope.Contains(file.Path, start.Line, end.Line) {
					pure := noPanicExpr(expr.X, pkg.TypesInfo)
					addSite(&Site{
						File: file.Path, Line: pos.Line, Column: pos.Column,
						StartLine: start.Line, EndLine: end.Line,
						Start: start.Offset, End: positions.Offset(expr.End()), OperatorAt: pos.Offset,
						Expression: text(expr), Bool: true,
						Pure:            pure,
						CanDropOperands: pure && canDrop(expr),
					})
				}
			}
		case *ast.BinaryExpr:
			pos := positions.PositionFor(expr.OpPos, false)
			start := positions.PositionFor(expr.Pos(), false)
			end := positions.PositionFor(expr.End()-1, false)
			if !scope.Contains(file.Path, start.Line, end.Line) {
				return true
			}
			leftStart, leftEnd := positions.Offset(expr.X.Pos()), positions.Offset(expr.X.End())
			rightStart, rightEnd := positions.Offset(expr.Y.Pos()), positions.Offset(expr.Y.End())
			op := operator(expr.Op)
			if op != 0 && safeStatement(stack, pkg.TypesInfo, safety) && validOperand(expr.X, pkg.TypesInfo) && validOperand(expr.Y, pkg.TypesInfo) {
				site := &Site{
					File: file.Path, Line: pos.Line, Column: pos.Column,
					StartLine: start.Line, EndLine: end.Line,
					Start: start.Offset, End: positions.Offset(expr.End()), OperatorAt: pos.Offset,
					LeftStart: leftStart, LeftEnd: leftEnd,
					RightStart: rightStart, RightEnd: rightEnd,
					Op: op, Left: text(expr.X), Right: text(expr.Y), Expression: text(expr),
				}
				site.String = stringsOK && stringOperands(expr, pkg.TypesInfo)
				if site.String || makeIntegerSite(site, expr, fn, stack, pkg) || makeFloatSite(site, expr, pkg.TypesInfo) {
					if site.Reversed {
						site.LeftStart, site.RightStart = site.RightStart, site.LeftStart
						site.LeftEnd, site.RightEnd = site.RightEnd, site.LeftEnd
					}
					if full && site.Domain != nil {
						constantOperand := expr.Y
						if site.Reversed {
							constantOperand = expr.X
						}
						if literal, ok := ast.Unparen(constantOperand).(*ast.BasicLit); ok && literal.Kind == token.INT {
							site.LiteralAt = positions.Offset(literal.Pos())
						}
					}
					site.Pure = noPanicExpr(expr.X, pkg.TypesInfo) && noPanicExpr(expr.Y, pkg.TypesInfo)
					site.CanDropOperands = full && site.Pure && canDrop(expr)
					addSite(site)
					return true
				}
				if full && isPlainBool(pkg.TypesInfo.TypeOf(expr)) &&
					(!inCaseOrKey(expr, stack) || inOrder(expr)) {
					site.Op = 0
					site.Bool = true
					site.Pure = noPanicExpr(expr, pkg.TypesInfo)
					site.CanDropOperands = site.Pure && canDrop(expr)
					addSite(site)
					return true
				}
			} else if op != 0 && full && isPlainBool(pkg.TypesInfo.TypeOf(expr)) && inOrder(expr) {
				// A comparison with a call in it: its result can be inverted,
				// but its operands are not recorded.
				addSite(&Site{
					File: file.Path, Line: pos.Line, Column: pos.Column,
					StartLine: start.Line, EndLine: end.Line,
					Start: start.Offset, End: positions.Offset(expr.End()), OperatorAt: pos.Offset,
					LeftStart: leftStart, LeftEnd: leftEnd,
					RightStart: rightStart, RightEnd: rightEnd,
					Left: text(expr.X), Right: text(expr.Y), Expression: text(expr), Bool: true,
				})
				return true
			} else if full && (expr.Op == token.LAND || expr.Op == token.LOR) &&
				isPlainBool(pkg.TypesInfo.TypeOf(expr)) &&
				!isMapKey(expr, stack) && selfContained(expr) {
				logicOp := uint64(1)
				if expr.Op == token.LOR {
					logicOp = 2
				}
				addSite(&Site{
					File: file.Path, Line: pos.Line, Column: pos.Column,
					StartLine: start.Line, EndLine: end.Line,
					Start: start.Offset, End: positions.Offset(expr.End()), OperatorAt: pos.Offset,
					LeftStart: leftStart, LeftEnd: leftEnd,
					RightStart: rightStart, RightEnd: rightEnd,
					Left: text(expr.X), Right: text(expr.Y), Expression: text(expr),
					Logic: true, ArithOp: logicOp,
					CanDropLeft:     canDrop(expr.X),
					CanDropRight:    canDrop(expr.Y),
					CanDropOperands: canDrop(expr),
					PureLeft:        noPanicExpr(expr.X, pkg.TypesInfo),
					PureRight:       noPanicExpr(expr.Y, pkg.TypesInfo),
				})
				return true
			} else if full {
				if code := arithCode(expr.Op); code != 0 && makeArithSite(expr, pkg.TypesInfo, floats) &&
					!inUnsafePointerConversion(stack, pkg.TypesInfo) &&
					(safeStatement(stack, pkg.TypesInfo, safety) && validOperand(expr.X, pkg.TypesInfo) && validOperand(expr.Y, pkg.TypesInfo) ||
						inOrder(expr)) {
					addSite(&Site{
						File: file.Path, Line: pos.Line, Column: pos.Column,
						StartLine: start.Line, EndLine: end.Line,
						Start: start.Offset, End: positions.Offset(expr.End()), OperatorAt: pos.Offset,
						LeftStart: leftStart, LeftEnd: leftEnd,
						RightStart: rightStart, RightEnd: rightEnd,
						Left: text(expr.X), Right: text(expr.Y), Expression: text(expr),
						Arith: true, ArithOp: code, Number: !hasIntegerType(pkg.TypesInfo.TypeOf(expr)),
					})
					return true
				}
				if code := shiftCode(expr.Op); code != 0 && safeStatement(stack, pkg.TypesInfo, safety) &&
					validOperand(expr.X, pkg.TypesInfo) && validOperand(expr.Y, pkg.TypesInfo) {
					if ok, untyped := makeShiftSite(expr, pkg.TypesInfo); ok {
						addSite(&Site{
							File: file.Path, Line: pos.Line, Column: pos.Column,
							StartLine: start.Line, EndLine: end.Line,
							Start: start.Offset, End: positions.Offset(expr.End()), OperatorAt: pos.Offset,
							LeftStart: leftStart, LeftEnd: leftEnd,
							RightStart: rightStart, RightEnd: rightEnd,
							Left: text(expr.X), Right: text(expr.Y), Expression: text(expr),
							Shift: true, UntypedShift: untyped, ArithOp: code,
						})
						return true
					}
				}
			}
		}
		return true
	})
}

func arithCode(tok token.Token) uint64 {
	switch tok {
	case token.ADD:
		return 1
	case token.SUB:
		return 2
	case token.MUL:
		return 3
	case token.QUO:
		return 4
	case token.REM:
		return 5
	case token.AND:
		return 6
	case token.OR:
		return 7
	case token.XOR:
		return 8
	case token.AND_NOT:
		return 9
	}
	return 0
}

func shiftCode(tok token.Token) uint64 {
	switch tok {
	case token.SHL:
		return 10
	case token.SHR:
		return 11
	}
	return 0
}

func compoundArithCode(tok token.Token) uint64 {
	switch tok {
	case token.ADD_ASSIGN:
		return 1
	case token.SUB_ASSIGN:
		return 2
	case token.MUL_ASSIGN:
		return 3
	case token.QUO_ASSIGN:
		return 4
	case token.REM_ASSIGN:
		return 5
	case token.AND_ASSIGN:
		return 6
	case token.OR_ASSIGN:
		return 7
	case token.XOR_ASSIGN:
		return 8
	case token.AND_NOT_ASSIGN:
		return 9
	}
	return 0
}

func makeShiftSite(expr *ast.BinaryExpr, info *types.Info) (bool, bool) {
	resType := info.TypeOf(expr)
	if resType == nil {
		return false, false
	}
	if _, tp := resType.(*types.TypeParam); tp {
		return false, false
	}
	basic, ok := resType.Underlying().(*types.Basic)
	if !ok || basic.Info()&types.IsInteger == 0 || basic.Info()&types.IsUntyped != 0 {
		return false, false
	}
	if info.Types[expr.X].Value != nil {
		return false, false
	}
	xType := info.TypeOf(expr.X)
	if xType == nil || !types.Identical(xType, resType) || hasContextualShift(expr.X, info) {
		return false, false
	}
	yTV := info.Types[expr.Y]
	if yTV.Type == nil || hasContextualShift(expr.Y, info) {
		return false, false
	}
	if _, tp := yTV.Type.(*types.TypeParam); tp {
		return false, false
	}
	yBasic, ok := yTV.Type.Underlying().(*types.Basic)
	if !ok {
		return false, false
	}
	if yTV.Value != nil {
		if constant.Sign(yTV.Value) < 0 {
			return false, false
		}
		intVal := constant.ToInt(yTV.Value)
		if intVal.Kind() != constant.Int {
			return false, false
		}
		if _, exact := constant.Uint64Val(intVal); !exact {
			return false, false
		}
		return true, yBasic.Info()&types.IsUntyped != 0
	}
	return yBasic.Info()&types.IsInteger != 0 && yBasic.Info()&types.IsUntyped == 0, false
}

func isAddressableInteger(expr ast.Expr, info *types.Info) bool {
	tv := info.Types[expr]
	if !tv.Addressable() || tv.Type == nil {
		return false
	}
	if _, tp := tv.Type.(*types.TypeParam); tp {
		return false
	}
	basic, ok := tv.Type.Underlying().(*types.Basic)
	return ok && basic.Info()&types.IsInteger != 0 && basic.Info()&types.IsUntyped == 0
}

func makeCompoundAssignSite(lhs, rhs ast.Expr, info *types.Info, floats bool) bool {
	if !isAddressableInteger(lhs, info) &&
		!(info.Types[lhs].Addressable() && hasNumberType(info.TypeOf(lhs)) && (floats || !hasFloatType(info.TypeOf(lhs)))) {
		return false
	}
	lhsType := info.TypeOf(lhs)
	rhsTV := info.Types[rhs]
	if rhsTV.Type == nil || hasContextualShift(rhs, info) {
		return false
	}
	if rhsTV.Value != nil {
		return true
	}
	return types.Identical(rhsTV.Type, lhsType)
}

// inConstDecl は祖先に const 宣言があるかを返す。const の初期値をプローブ呼び出しに書き換えると定数でなくなる。
func inConstDecl(ancestors []ast.Node) bool {
	for _, node := range ancestors {
		if decl, ok := node.(*ast.GenDecl); ok && decl.Tok == token.CONST {
			return true
		}
	}
	return false
}

// countLocalReads はローカル変数ごとの読み取り回数を数える。
// 代入先（=、:= の再宣言、range の = 代入、複合代入、++/--）は読み取りに数えない。
// 複合代入と ++/-- はコンパイラ上は使用に当たるが、数えないほうが canDrop を false に倒すので安全側になる。
func countLocalReads(fn *ast.FuncDecl, info *types.Info) map[*types.Var]int {
	locals := make(map[*types.Var]bool)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if v, ok := info.Defs[id].(*types.Var); ok && !v.IsField() {
				locals[v] = true
			}
		}
		if v, ok := info.Implicits[n].(*types.Var); ok {
			locals[v] = true
		}
		return true
	})
	if len(locals) == 0 {
		return nil
	}
	reads := make(map[*types.Var]int, len(locals))
	assignLHS := make(map[*ast.Ident]bool)
	markTarget := func(expr ast.Expr) {
		if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
			assignLHS[id] = true
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range s.Lhs {
				markTarget(lhs)
			}
		case *ast.RangeStmt:
			if s.Tok == token.ASSIGN {
				if s.Key != nil {
					markTarget(s.Key)
				}
				if s.Value != nil {
					markTarget(s.Value)
				}
			}
		case *ast.IncDecStmt:
			markTarget(s.X)
		}
		if id, ok := n.(*ast.Ident); ok && !assignLHS[id] {
			if v, ok := info.Uses[id].(*types.Var); ok && locals[v] {
				reads[v]++
			}
		}
		return true
	})
	return reads
}

func canDropWithoutCompileError(expr ast.Expr, localReads map[*types.Var]int, info *types.Info) bool {
	var usedInExpr map[*types.Var]int
	safe := true
	ast.Inspect(expr, func(n ast.Node) bool {
		if !safe {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := info.Uses[id]
		if obj == nil {
			return true
		}
		if _, isPkg := obj.(*types.PkgName); isPkg {
			safe = false
			return false
		}
		if v, ok := obj.(*types.Var); ok {
			if total, isLocal := localReads[v]; isLocal {
				if usedInExpr == nil {
					usedInExpr = make(map[*types.Var]int)
				}
				usedInExpr[v]++
				if usedInExpr[v] >= total {
					safe = false
					return false
				}
			}
		}
		return true
	})
	return safe
}

func noPanicExpr(expr ast.Expr, info *types.Info) bool {
	if expr == nil {
		return false
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		return true
	case *ast.ParenExpr:
		return noPanicExpr(e.X, info)
	case *ast.Ident:
		return true
	case *ast.SelectorExpr:
		sel := info.Selections[e]
		if sel == nil {
			return true
		}
		return !sel.Indirect() && noPanicExpr(e.X, info)
	case *ast.UnaryExpr:
		return e.Op != token.ARROW && noPanicExpr(e.X, info)
	case *ast.BinaryExpr:
		switch e.Op {
		case token.QUO, token.REM:
			tv := info.Types[e.Y]
			if tv.Value == nil || constant.Sign(tv.Value) == 0 {
				return false
			}
		case token.SHL, token.SHR:
			tv := info.Types[e.Y]
			if tv.Value == nil {
				if tv.Type == nil {
					return false
				}
				basic, ok := tv.Type.Underlying().(*types.Basic)
				if !ok || basic.Info()&types.IsUnsigned == 0 {
					return false
				}
			}
		case token.EQL, token.NEQ:
			xNil := isNilIdent(e.X, info)
			yNil := isNilIdent(e.Y, info)
			if !xNil && !yNil {
				if !noPanicComparableType(info.TypeOf(e.X)) || !noPanicComparableType(info.TypeOf(e.Y)) {
					return false
				}
			}
		}
		return noPanicExpr(e.X, info) && noPanicExpr(e.Y, info)
	case *ast.CallExpr:
		return isLenOrCap(e, info) && noPanicExpr(e.Args[0], info)
	}
	return false
}

func noPanicComparableType(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Basic, *types.Pointer, *types.Chan:
		return true
	case *types.Array:
		return noPanicComparableType(u.Elem())
	case *types.Struct:
		for i := range u.NumFields() {
			if !noPanicComparableType(u.Field(i).Type()) {
				return false
			}
		}
		return true
	}
	return false
}

func isPlainBool(t types.Type) bool {
	return t != nil && (types.Identical(t, types.Typ[types.Bool]) || types.Identical(t, types.Typ[types.UntypedBool]))
}

func isNilIdent(expr ast.Expr, info *types.Info) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && info.Uses[id] == types.Universe.Lookup("nil")
}

func makeArithSite(expr *ast.BinaryExpr, info *types.Info, floats bool) bool {
	resType := info.TypeOf(expr)
	if !hasIntegerType(resType) && !(hasNumberType(resType) && (floats || !hasFloatType(resType))) {
		return false
	}
	xType, yType := info.TypeOf(expr.X), info.TypeOf(expr.Y)
	if xType == nil || yType == nil {
		return false
	}
	xConcrete := types.Identical(xType, resType) && info.Types[expr.X].Value == nil && !hasContextualShift(expr.X, info)
	yConcrete := types.Identical(yType, resType) && info.Types[expr.Y].Value == nil && !hasContextualShift(expr.Y, info)
	xOK := xConcrete || info.Types[expr.X].Value != nil
	yOK := yConcrete || info.Types[expr.Y].Value != nil
	if !xOK || !yOK || (!xConcrete && !yConcrete) {
		return false
	}
	if hasContextualShift(expr.X, info) || hasContextualShift(expr.Y, info) {
		return false
	}
	return true
}

var integerKinds = []types.BasicKind{types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
	types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr}

var integerConstraint = constraintOf(integerKinds...)
var numberConstraint = constraintOf(slices.Concat(integerKinds, []types.BasicKind{types.Float32, types.Float64})...)

// constraintOf returns the constraint of the probe functions for these kinds.
func constraintOf(kinds ...types.BasicKind) *types.Interface {
	terms := make([]*types.Term, len(kinds))
	for i, kind := range kinds {
		terms[i] = types.NewTerm(true, types.Typ[kind])
	}
	return types.NewInterfaceType(nil, []types.Type{types.NewUnion(terms)}).Complete()
}

func satisfies(typ types.Type, constraint *types.Interface) bool {
	if typ == nil {
		return false
	}
	switch t := typ.Underlying().(type) {
	case *types.Basic:
		if t.Info()&types.IsUntyped != 0 {
			return false
		}
	case *types.Interface:
		if _, parameter := types.Unalias(typ).(*types.TypeParam); !parameter {
			return false
		}
	default:
		return false
	}
	return types.Satisfies(typ, constraint)
}

// hasIntegerType reports whether typ is a typed integer, or a type parameter
// that only integers satisfy.
func hasIntegerType(typ types.Type) bool { return satisfies(typ, integerConstraint) }

func hasNumberType(typ types.Type) bool { return satisfies(typ, numberConstraint) }

// hasFloatType reports whether typ is, or can be instantiated with, a float.
func hasFloatType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if _, parameter := types.Unalias(typ).(*types.TypeParam); parameter {
		return admits(typ.Underlying(), types.Float32) || admits(typ.Underlying(), types.Float64)
	}
	basic, ok := typ.Underlying().(*types.Basic)
	return ok && basic.Info()&types.IsFloat != 0
}

// admits reports whether the type set of a constraint can have a type whose
// underlying type is of this kind. It ignores methods, so it may be true for a
// type set that is empty.
func admits(constraint types.Type, kind types.BasicKind) bool {
	switch t := constraint.Underlying().(type) {
	case *types.Basic:
		return t.Kind() == kind
	case *types.Interface:
		for i := range t.NumEmbeddeds() {
			union, ok := types.Unalias(t.EmbeddedType(i)).(*types.Union)
			if !ok {
				if !admits(t.EmbeddedType(i), kind) {
					return false
				}
				continue
			}
			found := false
			for j := range union.Len() {
				found = found || admits(union.Term(j).Type(), kind)
			}
			if !found {
				return false
			}
		}
		return true
	}
	return false
}

func hasContextualShift(expr ast.Expr, info *types.Info) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		b, ok := n.(*ast.BinaryExpr)
		if ok && (b.Op == token.SHL || b.Op == token.SHR) {
			if tv, ok := info.Types[b.X]; ok && tv.Value != nil {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func parameterOrLiteralOrNil(expr ast.Expr, fn *ast.FuncDecl, info *types.Info) bool {
	if ident, ok := ast.Unparen(expr).(*ast.Ident); ok && info.Uses[ident] == types.Universe.Lookup("nil") {
		return true
	}
	return parameterOrLiteral(expr, fn, info)
}

func inCaseOrKey(current ast.Node, ancestors []ast.Node) bool {
	child := current
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch a := ancestors[i].(type) {
		case *ast.CaseClause:
			for _, item := range a.List {
				if item == child {
					return true
				}
			}
			return false
		case *ast.KeyValueExpr:
			if a.Key == child {
				return true
			}
		case ast.Stmt, *ast.FuncLit:
			return false
		}
		child = ancestors[i]
	}
	return false
}

// isMapKey reports whether current is part of the key of a composite literal.
func isMapKey(current ast.Node, ancestors []ast.Node) bool {
	child := current
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch a := ancestors[i].(type) {
		case *ast.KeyValueExpr:
			if a.Key == child {
				return true
			}
		case ast.Stmt:
			return false
		}
		child = ancestors[i]
	}
	return false
}

func hasNestedComparison(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if b, ok := n.(*ast.BinaryExpr); ok && operator(b.Op) != 0 {
			found = true
			return false
		}
		return !found
	})
	return found
}

func parameterOrLiteral(expr ast.Expr, fn *ast.FuncDecl, info *types.Info) bool {
	switch operand := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		object := info.Uses[operand]
		if object != nil {
			for _, field := range fn.Type.Params.List {
				for _, parameter := range field.Names {
					if object == info.Defs[parameter] {
						return true
					}
				}
			}
		}
	}
	return false
}

func safeStatement(ancestors []ast.Node, info *types.Info, cache map[ast.Stmt]bool) bool {
	for i := len(ancestors) - 1; i >= 0; i-- {
		stmt, ok := ancestors[i].(ast.Stmt)
		if !ok {
			continue
		}
		if value, checked := cache[stmt]; checked {
			return value
		}
		value := safeEvaluation(stmt, info)
		cache[stmt] = value
		return value
	}
	return false
}

func safeEvaluation(stmt ast.Stmt, info *types.Info) bool {
	var nodes []ast.Node
	switch s := stmt.(type) {
	case *ast.IfStmt:
		nodes = []ast.Node{s.Cond}
	case *ast.ForStmt:
		if s.Cond != nil {
			nodes = []ast.Node{s.Cond}
		}
	case *ast.SwitchStmt:
		if s.Tag != nil {
			nodes = []ast.Node{s.Tag}
		}
	case *ast.CaseClause:
		for _, expr := range s.List {
			nodes = append(nodes, expr)
		}
	case *ast.RangeStmt:
		blank, isIdent := s.Value.(*ast.Ident)
		if s.Value == nil || isIdent && blank.Name == "_" {
			typ := info.TypeOf(s.X)
			if typ == nil {
				return false
			}
			if _, parameter := typ.(*types.TypeParam); parameter {
				return false
			}
			kind := typ.Underlying()
			if pointer, ok := kind.(*types.Pointer); ok {
				kind = pointer.Elem().Underlying()
			}
			if _, array := kind.(*types.Array); array {
				return false
			}
		}
		nodes = []ast.Node{s.X}
	case *ast.ReturnStmt, *ast.AssignStmt, *ast.DeclStmt, *ast.IncDecStmt:
		nodes = []ast.Node{stmt}
	default:
		return false
	}
	safe := true
	for _, node := range nodes {
		ast.Inspect(node, func(node ast.Node) bool {
			if expression, ok := node.(ast.Expr); ok && info.Types[expression].Value != nil {
				return false
			}
			switch child := node.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				// A conversion or len/cap call is not a general function evaluation.
				safe = safe && (info.Types[child.Fun].IsType() || isLenOrCap(child, info))
			case *ast.UnaryExpr:
				safe = safe && child.Op != token.ARROW
			}
			return safe
		})
	}
	return safe
}

func isLenOrCap(call *ast.CallExpr, info *types.Info) bool {
	if len(call.Args) != 1 || info.Types[call].Value != nil {
		return false
	}
	ident, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return false
	}
	builtin, ok := info.Uses[ident].(*types.Builtin)
	return ok && (builtin.Name() == "len" || builtin.Name() == "cap")
}

func runtimeNamesAvailable(scope *types.Scope, testDecls map[string]bool) bool {
	for _, name := range strings.Fields("int int8 int16 int32 int64 uint uint8 uint16 uint32 uint64 uintptr float32 float64 bool nil len panic comparable") {
		if scope.Lookup(name) != nil || testDecls[name] {
			return false
		}
	}
	return true
}

func samePackageTestDecls(dir, pkgName string) map[string]bool {
	decls := make(map[string]bool)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return decls
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		tree, err := parser.ParseFile(fset, entry.Name(), data, parser.SkipObjectResolution)
		if err != nil || tree.Name.Name != pkgName {
			continue
		}
		for _, decl := range tree.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					decls[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.ValueSpec:
						for _, id := range s.Names {
							decls[id.Name] = true
						}
					case *ast.TypeSpec:
						decls[s.Name.Name] = true
					}
				}
			}
		}
	}
	return decls
}

func hasCompilerDirective(fn *ast.FuncDecl) bool {
	if fn.Doc != nil {
		for _, comment := range fn.Doc.List {
			if strings.HasPrefix(comment.Text, "//go:") {
				return true
			}
		}
	}
	return false
}

func validOperand(expr ast.Expr, info *types.Info) bool {
	switch e := expr.(type) {
	case *ast.Ident, *ast.BasicLit:
		return true
	case *ast.ParenExpr:
		return validOperand(e.X, info)
	case *ast.SelectorExpr:
		return validOperand(e.X, info)
	case *ast.IndexExpr:
		return validOperand(e.X, info) && validOperand(e.Index, info)
	case *ast.StarExpr:
		return validOperand(e.X, info)
	case *ast.UnaryExpr:
		return (e.Op == token.ADD || e.Op == token.SUB || e.Op == token.XOR) && validOperand(e.X, info)
	case *ast.BinaryExpr:
		return e.Op >= token.ADD && e.Op <= token.AND_NOT && validOperand(e.X, info) && validOperand(e.Y, info)
	case *ast.CallExpr:
		return isLenOrCap(e, info) && validOperand(e.Args[0], info)
	}
	return false
}

func makeIntegerSite(site *Site, expr *ast.BinaryExpr, fn *ast.FuncDecl, stack []ast.Node, pkg *packages.Package) bool {
	left, right := pkg.TypesInfo.Types[expr.X], pkg.TypesInfo.Types[expr.Y]
	if left.Type == nil || right.Type == nil || left.Value != nil && right.Value != nil {
		return false
	}
	variable := expr.X
	reversed := false
	if left.Value != nil {
		left, right = right, left
		reversed = true
		variable = expr.Y
	}
	basic, ok := left.Type.Underlying().(*types.Basic)
	if !ok || basic.Info()&types.IsInteger == 0 || basic.Info()&types.IsUntyped != 0 {
		return false
	}
	if right.Value == nil {
		if !types.Identical(left.Type, right.Type) {
			return false
		}
		if reversed {
			site.Left, site.Right = site.Right, site.Left
			site.Op = site.Op.Reverse()
			site.Reversed = true
		}
		site.Margin = true
		return true
	}
	if right.Value.Kind() != constant.Int {
		return false
	}
	if rightBasic, ok := right.Type.Underlying().(*types.Basic); !ok ||
		(rightBasic.Info()&types.IsUntyped == 0 && !types.Identical(left.Type, right.Type)) {
		return false
	}
	bits := pkg.TypesSizes.Sizeof(left.Type) * 8
	if bits <= 0 || bits > 64 {
		return false
	}
	widthMask := uint64(math.MaxUint64) >> (64 - bits)
	var domain analysis.Domain
	if basic.Info()&types.IsUnsigned != 0 {
		value, ok := constant.Uint64Val(right.Value)
		if !ok {
			return false
		}
		domain = analysis.Domain{High: widthMask, WidthMask: widthMask, Pivot: value}
	} else {
		value, ok := constant.Int64Val(right.Value)
		if !ok {
			return false
		}
		domain = analysis.Domain{
			Low: analysis.RankSigned(math.MinInt64 >> (64 - bits)), High: analysis.RankSigned(math.MaxInt64 >> (64 - bits)),
			WidthMask: widthMask, Pivot: analysis.RankSigned(value), Signed: true,
		}
	}
	if reversed {
		site.Left, site.Right = site.Right, site.Left
		site.Op = site.Op.Reverse()
		site.Reversed = true
	}
	site.Duration = isTimeDuration(left.Type)
	if site.Duration {
		site.DurationDefaultFallback = isDurationDefaultFallback(expr, variable, reversed, right.Value, stack, pkg.TypesInfo)
	}
	site.HTTPClientStatusCode = isHTTPClientStatusCode(variable, fn, pkg.TypesInfo)
	site.Domain = &domain
	constrainOperand(site.Domain, variable, pkg.TypesInfo, bits)
	site.WitnessBlocker = directReturnBlocker(fn, expr)
	if site.WitnessBlocker == "" {
		site.WitnessBlocker = findCallArguments(site, directWitnessIdent(variable, pkg.TypesInfo), fn, pkg.TypesInfo)
	}
	return true
}

func isTimeDuration(typ types.Type) bool {
	if typ == nil {
		return false
	}
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Pkg().Path() == "time" && named.Obj().Name() == "Duration"
}

func isDurationDefaultFallback(expr *ast.BinaryExpr, variable ast.Expr, reversed bool, rightVal constant.Value, stack []ast.Node, info *types.Info) bool {
	if info == nil || rightVal == nil || constant.Sign(rightVal) != 0 {
		return false
	}
	if !reversed {
		if expr.Op != token.LEQ && expr.Op != token.LSS {
			return false
		}
	} else {
		if expr.Op != token.GEQ && expr.Op != token.GTR {
			return false
		}
	}
	var ifStmt *ast.IfStmt
	for i := len(stack) - 1; i >= 0; i-- {
		if _, isParen := stack[i].(*ast.ParenExpr); isParen {
			continue
		}
		ifStmt, _ = stack[i].(*ast.IfStmt)
		break
	}
	if ifStmt == nil || ifStmt.Else != nil || ifStmt.Init != nil || ast.Unparen(ifStmt.Cond) != expr {
		return false
	}
	if ifStmt.Body == nil || len(ifStmt.Body.List) != 1 {
		return false
	}
	assign, ok := ifStmt.Body.List[0].(*ast.AssignStmt)
	if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return false
	}
	if !sameSimpleExpr(assign.Lhs[0], variable) {
		return false
	}
	tv, ok := info.Types[assign.Rhs[0]]
	return ok && tv.Value != nil && constant.Sign(tv.Value) > 0
}

func sameSimpleExpr(a, b ast.Expr) bool {
	a = ast.Unparen(a)
	b = ast.Unparen(b)
	switch ea := a.(type) {
	case *ast.Ident:
		eb, ok := b.(*ast.Ident)
		return ok && ea.Name == eb.Name
	case *ast.SelectorExpr:
		eb, ok := b.(*ast.SelectorExpr)
		return ok && ea.Sel.Name == eb.Sel.Name && sameSimpleExpr(ea.X, eb.X)
	}
	return false
}

func isHTTPResponseNamedType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	t := types.Unalias(typ)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	return named.Obj().Pkg().Path() == "net/http" && named.Obj().Name() == "Response"
}

func isHTTPResponseStatusCode(expr ast.Expr, info *types.Info) bool {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || sel.Sel.Name != "StatusCode" || info == nil {
		return false
	}
	selection, ok := info.Selections[sel]
	if !ok || selection == nil || selection.Kind() != types.FieldVal {
		return false
	}
	owner := selection.Recv()
	idx := selection.Index()
	for i := 0; i < len(idx)-1; i++ {
		t := types.Unalias(owner)
		if ptr, ok := t.(*types.Pointer); ok {
			t = types.Unalias(ptr.Elem())
		}
		st, ok := t.Underlying().(*types.Struct)
		if !ok || idx[i] < 0 || idx[i] >= st.NumFields() {
			return false
		}
		owner = st.Field(idx[i]).Type()
	}
	return isHTTPResponseNamedType(owner)
}

func isHTTPClientStatusCode(variable ast.Expr, fn *ast.FuncDecl, info *types.Info) bool {
	if fn == nil || fn.Body == nil || !isHTTPResponseStatusCode(variable, info) {
		return false
	}
	sel, ok := ast.Unparen(variable).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok {
		return false
	}
	v, ok := info.Uses[id].(*types.Var)
	if !ok || v == nil {
		return false
	}
	// Reject function parameters, receivers, and named results: callers may pass arbitrary *http.Response values.
	if isFuncParamOrResult(v, fn, info) {
		return false
	}
	foundClientAssign := false
	nonClientAssign := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if nonClientAssign || n == nil {
			return false
		}
		switch s := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range s.Lhs {
				if isFieldOfVar(lhs, v, info) {
					nonClientAssign = true
					return false
				}
				lhsID, ok := ast.Unparen(lhs).(*ast.Ident)
				if !ok {
					continue
				}
				if info.Defs[lhsID] != v && info.Uses[lhsID] != v {
					continue
				}
				var rhs ast.Expr
				if len(s.Rhs) == 1 {
					if i != 0 {
						nonClientAssign = true
						return false
					}
					rhs = s.Rhs[0]
				} else if i < len(s.Rhs) {
					rhs = s.Rhs[i]
				}
				if isStandardHTTPClientCall(rhs, info) {
					foundClientAssign = true
				} else {
					nonClientAssign = true
					return false
				}
			}
			for _, rhs := range s.Rhs {
				if isVarIdent(rhs, v, info) {
					nonClientAssign = true
					return false
				}
			}
		case *ast.IncDecStmt:
			if isFieldOfVar(s.X, v, info) {
				nonClientAssign = true
				return false
			}
		case *ast.UnaryExpr:
			if s.Op == token.AND && (isVarIdent(s.X, v, info) || isFieldOfVar(s.X, v, info)) {
				nonClientAssign = true
				return false
			}
		case *ast.CallExpr:
			for _, arg := range s.Args {
				if isVarIdent(arg, v, info) {
					nonClientAssign = true
					return false
				}
			}
		case *ast.ValueSpec:
			for i, name := range s.Names {
				if info.Defs[name] != v {
					continue
				}
				if i < len(s.Values) && isStandardHTTPClientCall(s.Values[i], info) {
					foundClientAssign = true
				} else {
					nonClientAssign = true
					return false
				}
			}
			for _, val := range s.Values {
				if isVarIdent(val, v, info) {
					nonClientAssign = true
					return false
				}
			}
		}
		return true
	})
	return foundClientAssign && !nonClientAssign
}

func isVarIdent(expr ast.Expr, v *types.Var, info *types.Info) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && info.Uses[id] == v
}

func isFieldOfVar(expr ast.Expr, v *types.Var, info *types.Info) bool {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	return isVarIdent(sel.X, v, info)
}

func isFuncParamOrResult(v *types.Var, fn *ast.FuncDecl, info *types.Info) bool {
	checkList := func(fl *ast.FieldList) bool {
		if fl == nil {
			return false
		}
		for _, field := range fl.List {
			for _, name := range field.Names {
				if info.Defs[name] == v {
					return true
				}
			}
		}
		return false
	}
	if checkList(fn.Recv) {
		return true
	}
	if fn.Type != nil && (checkList(fn.Type.Params) || checkList(fn.Type.Results)) {
		return true
	}
	return false
}

func isStandardHTTPClientCall(expr ast.Expr, info *types.Info) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || info == nil {
		return false
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel == nil {
		return false
	}
	fnObj, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || fnObj == nil || fnObj.Pkg() == nil || fnObj.Pkg().Path() != "net/http" {
		return false
	}
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok {
		return false
	}
	if sig.Recv() == nil {
		switch fnObj.Name() {
		case "Get", "Head", "Post", "PostForm":
			return true
		}
		return false
	}
	recv := types.Unalias(sig.Recv().Type())
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = types.Unalias(ptr.Elem())
	}
	named, ok := recv.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	if named.Obj().Pkg().Path() != "net/http" || named.Obj().Name() != "Client" {
		return false
	}
	switch fnObj.Name() {
	case "Do", "Get", "Head", "Post", "PostForm":
		return true
	}
	return false
}

func directWitnessIdent(expr ast.Expr, info *types.Info) *ast.Ident {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return e
	case *ast.BinaryExpr:
		if e.Op == token.AND {
			if info.Types[e.Y].Value != nil {
				if id, ok := ast.Unparen(e.X).(*ast.Ident); ok {
					return id
				}
			}
			if info.Types[e.X].Value != nil {
				if id, ok := ast.Unparen(e.Y).(*ast.Ident); ok {
					return id
				}
			}
		} else if e.Op == token.AND_NOT && info.Types[e.Y].Value != nil {
			if id, ok := ast.Unparen(e.X).(*ast.Ident); ok {
				return id
			}
		}
	}
	return nil
}

func makeFloatSite(site *Site, expr *ast.BinaryExpr, info *types.Info) bool {
	left, right := info.Types[expr.X], info.Types[expr.Y]
	if left.Type == nil || right.Type == nil || left.Value != nil && right.Value != nil {
		return false
	}
	reversed := false
	if left.Value != nil {
		left, right = right, left
		reversed = true
	}
	basic, ok := left.Type.Underlying().(*types.Basic)
	if !ok || basic.Info()&types.IsFloat == 0 || basic.Info()&types.IsUntyped != 0 {
		return false
	}
	if right.Value == nil {
		if !types.Identical(left.Type, right.Type) {
			return false
		}
		if reversed {
			site.Left, site.Right = site.Right, site.Left
			site.Op = site.Op.Reverse()
			site.Reversed = true
		}
		site.Float = true
		return true
	}
	if right.Value.Kind() != constant.Float && right.Value.Kind() != constant.Int {
		return false
	}
	if rightBasic, ok := right.Type.Underlying().(*types.Basic); !ok ||
		(rightBasic.Info()&types.IsUntyped == 0 && !types.Identical(left.Type, right.Type)) {
		return false
	}
	if reversed {
		site.Left, site.Right = site.Right, site.Left
		site.Op = site.Op.Reverse()
		site.Reversed = true
	}
	site.Float = true
	return true
}

func constrainOperand(domain *analysis.Domain, expr ast.Expr, info *types.Info, bits int64) {
	if attainable, _, ok := computeAttainable(domain, expr, info, bits); ok {
		domain.Attainable = &attainable
	}
}

func isUnconstrainedValueExpr(expr ast.Expr, info *types.Info) bool {
	e := ast.Unparen(expr)
	if info.Types[e].Value != nil {
		return false
	}
	switch n := e.(type) {
	case *ast.Ident:
		return true
	case *ast.SelectorExpr:
		return isUnconstrainedValueExpr(n.X, info)
	case *ast.StarExpr:
		return validOperand(n.X, info)
	}
	return false
}

func computeAttainable(domain *analysis.Domain, expr ast.Expr, info *types.Info, bits int64) (analysis.Attainable, bool, bool) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.CallExpr:
		if isLenOrCap(e, info) {
			if domain.Signed {
				return analysis.Attainable{Low: analysis.RankSigned(0), High: domain.High}, false, true
			}
			return analysis.Attainable{Low: 0, High: domain.High}, false, true
		}
	case *ast.BinaryExpr:
		switch e.Op {
		case token.AND:
			value := info.Types[e.Y].Value
			varExpr := e.X
			if value == nil {
				value = info.Types[e.X].Value
				varExpr = e.Y
			}
			bounds, ok := andAttainable(domain, value, false)
			if !ok {
				return analysis.Attainable{}, false, false
			}
			if isUnconstrainedValueExpr(varExpr, info) {
				return bounds, true, true
			}
			if inner, innerBitwise, innerOK := computeAttainable(domain, varExpr, info, bits); innerOK {
				bounds.ZeroBits |= inner.ZeroBits
				tightenBitwiseHigh(domain, &bounds)
				if !domain.Signed || (inner.Low >= analysis.RankSigned(0) && bounds.Low >= analysis.RankSigned(0)) {
					if inner.Low > bounds.Low {
						bounds.Low = inner.Low
					}
					if inner.High < bounds.High {
						bounds.High = inner.High
					}
				}
				if !innerBitwise {
					bounds.Conservative = true
				}
				return bounds, innerBitwise, true
			}
			bounds.Conservative = true
			return bounds, false, true
		case token.AND_NOT:
			value := info.Types[e.Y].Value
			bounds, ok := andAttainable(domain, value, true)
			if !ok {
				return analysis.Attainable{}, false, false
			}
			if isUnconstrainedValueExpr(e.X, info) {
				return bounds, true, true
			}
			if inner, innerBitwise, innerOK := computeAttainable(domain, e.X, info, bits); innerOK {
				bounds.ZeroBits |= inner.ZeroBits
				tightenBitwiseHigh(domain, &bounds)
				if !domain.Signed || (inner.Low >= analysis.RankSigned(0) && bounds.Low >= analysis.RankSigned(0)) {
					if inner.Low > bounds.Low {
						bounds.Low = inner.Low
					}
					if inner.High < bounds.High {
						bounds.High = inner.High
					}
				}
				if !innerBitwise {
					bounds.Conservative = true
				}
				return bounds, innerBitwise, true
			}
			bounds.Conservative = true
			return bounds, false, true
		case token.SHL:
			value := info.Types[e.Y].Value
			if value == nil || value.Kind() != constant.Int {
				return analysis.Attainable{}, false, false
			}
			shift, ok := constant.Uint64Val(value)
			if !ok {
				return analysis.Attainable{}, false, false
			}
			if shift == 0 {
				return computeAttainable(domain, e.X, info, bits)
			}
			if shift >= uint64(bits) {
				zero := uint64(0)
				if domain.Signed {
					zero = analysis.RankSigned(0)
				}
				return analysis.Attainable{Low: zero, High: zero, ZeroBits: domain.WidthMask, ExactRanks: []uint64{zero}}, true, true
			}
			zeroBits := (uint64(1) << shift) - 1
			var bounds analysis.Attainable
			if domain.Signed {
				maxPos := (domain.WidthMask >> 1) & ^zeroBits
				bounds = analysis.Attainable{Low: domain.Low, High: analysis.RankSigned(int64(maxPos)), ZeroBits: zeroBits}
			} else {
				bounds = analysis.Attainable{Low: 0, High: domain.WidthMask & ^zeroBits, ZeroBits: zeroBits}
			}
			if isUnconstrainedValueExpr(e.X, info) {
				return bounds, true, true
			}
			if inner, innerBitwise, innerOK := computeAttainable(domain, e.X, info, bits); innerOK {
				bounds.ZeroBits |= inner.ZeroBits << shift
				tightenBitwiseHigh(domain, &bounds)
				if !domain.Signed {
					if inner.High <= domain.WidthMask>>shift {
						lo := inner.Low << shift
						hi := inner.High << shift
						if lo > bounds.Low {
							bounds.Low = lo
						}
						if hi < bounds.High {
							bounds.High = hi
						}
					}
				} else if inner.Low >= analysis.RankSigned(0) {
					maxSigned := domain.WidthMask >> 1
					loVal := uint64(analysis.UnrankSigned(inner.Low))
					hiVal := uint64(analysis.UnrankSigned(inner.High))
					if hiVal <= maxSigned>>shift {
						lo := analysis.RankSigned(int64(loVal << shift))
						hi := analysis.RankSigned(int64(hiVal << shift))
						if lo > bounds.Low {
							bounds.Low = lo
						}
						if hi < bounds.High {
							bounds.High = hi
						}
					}
				}
				if !innerBitwise {
					bounds.Conservative = true
				}
				return bounds, innerBitwise, true
			}
			bounds.Conservative = true
			return bounds, false, true
		case token.MUL:
			value := info.Types[e.Y].Value
			varExpr := e.X
			if value == nil {
				value = info.Types[e.X].Value
				varExpr = e.Y
			}
			if value == nil || value.Kind() != constant.Int {
				return analysis.Attainable{}, false, false
			}
			var absFactor uint64
			if constant.Sign(value) < 0 {
				neg := constant.UnaryOp(token.SUB, value, 0)
				v, ok := constant.Uint64Val(neg)
				if !ok {
					return analysis.Attainable{}, false, false
				}
				absFactor = v
			} else {
				v, ok := constant.Uint64Val(value)
				if !ok {
					return analysis.Attainable{}, false, false
				}
				absFactor = v
			}
			if absFactor == 0 {
				zero := uint64(0)
				if domain.Signed {
					zero = analysis.RankSigned(0)
				}
				return analysis.Attainable{Low: zero, High: zero, ExactRanks: []uint64{zero}}, true, true
			}
			shift := int64(mathbits.TrailingZeros64(absFactor))
			if shift >= bits {
				zero := uint64(0)
				if domain.Signed {
					zero = analysis.RankSigned(0)
				}
				return analysis.Attainable{Low: zero, High: zero, ExactRanks: []uint64{zero}}, true, true
			}
			if shift == 0 {
				if isUnconstrainedValueExpr(varExpr, info) {
					return analysis.Attainable{}, false, false
				}
				return analysis.Attainable{}, false, false
			}
			zeroBits := (uint64(1) << shift) - 1
			var bounds analysis.Attainable
			if domain.Signed {
				maxPos := (domain.WidthMask >> 1) & ^zeroBits
				bounds = analysis.Attainable{Low: domain.Low, High: analysis.RankSigned(int64(maxPos)), ZeroBits: zeroBits}
			} else {
				bounds = analysis.Attainable{Low: 0, High: domain.WidthMask & ^zeroBits, ZeroBits: zeroBits}
			}
			if isUnconstrainedValueExpr(varExpr, info) {
				// Over fixed-width two's complement arithmetic mod 2^W, multiplying by any odd factor
				// is a bijection, so the image of v * (odd * 2^shift) equals the image of v << shift.
				return bounds, true, true
			}
			if inner, innerBitwise, innerOK := computeAttainable(domain, varExpr, info, bits); innerOK {
				isPurePowerOfTwo := (absFactor>>shift) == 1 && constant.Sign(value) > 0
				if isPurePowerOfTwo {
					bounds.ZeroBits |= inner.ZeroBits << shift
					tightenBitwiseHigh(domain, &bounds)
				}
				if !innerBitwise || !isPurePowerOfTwo {
					bounds.Conservative = true
				}
				return bounds, innerBitwise && isPurePowerOfTwo, true
			}
			bounds.Conservative = true
			return bounds, false, true
		case token.REM:
			value := info.Types[e.Y].Value
			if value == nil || value.Kind() != constant.Int {
				return analysis.Attainable{}, false, false
			}
			if constant.Sign(value) < 0 {
				value = constant.UnaryOp(token.SUB, value, 0)
			}
			mod, ok := constant.Uint64Val(value)
			if !ok || mod == 0 {
				return analysis.Attainable{}, false, false
			}
			limit := mod - 1
			if isUnconstrainedValueExpr(e.X, info) {
				if !domain.Signed {
					if limit > domain.High {
						limit = domain.High
					}
					return analysis.Attainable{Low: 0, High: limit}, false, true
				}
				hiRank := min(analysis.RankSigned(int64(limit)), domain.High)
				loRank := max(analysis.RankSigned(-int64(limit)), domain.Low)
				return analysis.Attainable{Low: loRank, High: hiRank}, false, true
			}
			inner, innerBitwise, innerOK := computeAttainable(domain, e.X, info, bits)
			if innerOK && innerBitwise {
				if !domain.Signed && mod&(mod-1) == 0 {
					mask := mod - 1
					return analysis.Attainable{
						Low:      0,
						High:     min(inner.High, mask&^inner.ZeroBits&domain.WidthMask),
						ZeroBits: ^mask | inner.ZeroBits,
					}, true, true
				}
				if mod <= 1024 {
					ranks := exactBitwiseRemainderRanks(domain, inner, mod, bits)
					return analysis.Attainable{
						Low:        ranks[0],
						High:       ranks[len(ranks)-1],
						ExactRanks: ranks,
					}, false, true
				}
			}
			if !domain.Signed {
				if limit > domain.High {
					limit = domain.High
				}
				return analysis.Attainable{Low: 0, High: limit, Conservative: true}, false, true
			}
			hiRank := min(analysis.RankSigned(int64(limit)), domain.High)
			loRank := analysis.RankSigned(-int64(limit))
			if innerOK && inner.Low >= analysis.RankSigned(0) {
				loRank = analysis.RankSigned(0)
			}
			loRank = max(loRank, domain.Low)
			return analysis.Attainable{Low: loRank, High: hiRank, Conservative: true}, false, true
		}
	}
	return analysis.Attainable{}, false, false
}

func tightenBitwiseHigh(domain *analysis.Domain, bounds *analysis.Attainable) {
	free := ^bounds.ZeroBits & domain.WidthMask
	if !domain.Signed {
		if free < bounds.High {
			bounds.High = free
		}
		if free == 0 {
			bounds.Low = 0
		}
		return
	}
	signBit := uint64(1) << 63
	maxPos := analysis.RankSigned(int64(free & (domain.WidthMask >> 1)))
	if maxPos < bounds.High {
		bounds.High = maxPos
	}
	if free&(domain.WidthMask&^(domain.WidthMask>>1)) == 0 && bounds.Low < signBit {
		bounds.Low = signBit
	}
}

func exactBitwiseRemainderRanks(domain *analysis.Domain, inner analysis.Attainable, mod uint64, bits int64) []uint64 {
	m := int(mod)
	freeBits := ^inner.ZeroBits & domain.WidthMask
	lowMask := domain.WidthMask
	var signMask uint64
	if domain.Signed {
		signMask = uint64(1) << (bits - 1)
		lowMask = signMask - 1
	}
	posRem := make([]bool, m)
	posRem[0] = true
	for b := int64(0); b < bits; b++ {
		bit := uint64(1) << b
		if bit&lowMask == 0 || freeBits&bit == 0 {
			continue
		}
		weight := int(bit % mod)
		if weight == 0 {
			continue
		}
		next := slices.Clone(posRem)
		for r, ok := range posRem {
			if ok {
				next[(r+weight)%m] = true
			}
		}
		posRem = next
	}
	var ranks []uint64
	if !domain.Signed {
		for r, ok := range posRem {
			if ok {
				ranks = append(ranks, uint64(r))
			}
		}
		slices.Sort(ranks)
		return ranks
	}
	seen := make(map[uint64]bool, m*2)
	if inner.High >= analysis.RankSigned(0) {
		for r, ok := range posRem {
			if ok {
				seen[analysis.RankSigned(int64(r))] = true
			}
		}
	}
	if inner.Low < analysis.RankSigned(0) && freeBits&signMask != 0 {
		signRem := int(signMask % mod)
		for r, ok := range posRem {
			if ok {
				negMagRem := (signRem - r + m) % m
				seen[analysis.RankSigned(-int64(negMagRem))] = true
			}
		}
	}
	if len(seen) == 0 {
		seen[analysis.RankSigned(0)] = true
	}
	for rank := range seen {
		ranks = append(ranks, rank)
	}
	slices.Sort(ranks)
	return ranks
}

func andAttainable(domain *analysis.Domain, value constant.Value, invert bool) (analysis.Attainable, bool) {
	if value == nil || value.Kind() != constant.Int {
		return analysis.Attainable{}, false
	}
	if !domain.Signed {
		mask, ok := constant.Uint64Val(value)
		if !ok {
			return analysis.Attainable{}, false
		}
		if invert {
			mask = ^mask
		}
		return analysis.Attainable{Low: 0, High: mask & domain.WidthMask, ZeroBits: ^mask}, true
	}
	signedMask, ok := constant.Int64Val(value)
	if !ok {
		return analysis.Attainable{}, false
	}
	if invert {
		signedMask = ^signedMask
	}
	um := uint64(signedMask)
	if signedMask >= 0 {
		hi := analysis.RankSigned(signedMask)
		if hi > domain.High {
			hi = domain.High
		}
		return analysis.Attainable{Low: analysis.RankSigned(0), High: hi, ZeroBits: ^um}, true
	}
	maxPos := int64(um & (domain.WidthMask >> 1))
	return analysis.Attainable{Low: domain.Low, High: analysis.RankSigned(maxPos), ZeroBits: ^um}, true
}

func stringOperands(expr *ast.BinaryExpr, info *types.Info) bool {
	left, right := info.Types[expr.X], info.Types[expr.Y]
	if left.Type == nil || right.Type == nil {
		return false
	}
	if left.Value != nil {
		left, right = right, left
	}
	basic, ok := left.Type.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.String && left.Value == nil &&
		(types.Identical(left.Type, right.Type) || right.Type == types.Typ[types.UntypedString] && right.Value != nil)
}

// directReturnBlocker returns why calling fn does not directly return the value
// of expr, or "" if it does.
func directReturnBlocker(fn *ast.FuncDecl, expr *ast.BinaryExpr) string {
	switch {
	case fn.Recv != nil:
		return "methods are not supported"
	case fn.Type.TypeParams != nil:
		return "generic functions are not supported"
	}
	if len(fn.Body.List) == 1 {
		statement, ok := fn.Body.List[0].(*ast.ReturnStmt)
		if ok && len(statement.Results) == 1 && ast.Unparen(statement.Results[0]) == expr {
			return ""
		}
	}
	return "the function does more than return this comparison"
}

// findCallArguments fills in the call that passes a chosen value as input. It
// returns why there is no such call, or "".
func findCallArguments(site *Site, input *ast.Ident, fn *ast.FuncDecl, info *types.Info) string {
	const notParameter = "the compared operand is not a parameter of the function"
	if input == nil {
		return notParameter
	}
	object := info.Uses[input]
	switch {
	case object == nil:
		return notParameter
	case fn.Name.Name == "_":
		return "the function has no name"
	case fn.Type.Params.NumFields() > 8:
		return "the function has more than 8 parameters"
	}
	const notScalar = "a parameter is unnamed or not a basic scalar"
	var args []string
	index := -1
	for _, field := range fn.Type.Params.List {
		typ := info.TypeOf(field.Type)
		if typ == nil || len(field.Names) == 0 {
			return notScalar
		}
		basic, ok := typ.Underlying().(*types.Basic)
		if !ok {
			return notScalar
		}
		var zero string
		switch {
		case basic.Info()&types.IsNumeric != 0:
			zero = "0"
		case basic.Info()&types.IsString != 0:
			zero = `""`
		case basic.Info()&types.IsBoolean != 0:
			zero = "0 != 0"
		default:
			return notScalar
		}
		for _, name := range field.Names {
			if info.Defs[name] == object {
				index = len(args)
			}
			args = append(args, zero)
		}
	}
	if index < 0 {
		return notParameter
	}
	site.Callable, site.Arguments, site.InputArgument = fn.Name.Name, args, index
	return ""
}

func operator(op token.Token) analysis.Operator {
	switch op {
	case token.LSS:
		return analysis.LT
	case token.LEQ:
		return analysis.LE
	case token.GTR:
		return analysis.GT
	case token.GEQ:
		return analysis.GE
	case token.EQL:
		return analysis.EQ
	case token.NEQ:
		return analysis.NE
	}
	return 0
}

// ParseIgnoreComments parses // and /* */ tmt:ignore directives into a 1-based line -> IgnoreDirective map.
func ParseIgnoreComments(fset *token.FileSet, syntax *ast.File, data []byte) map[int]IgnoreDirective {
	if fset == nil || syntax == nil {
		return nil
	}
	positions := fset.File(syntax.Pos())
	if positions == nil {
		return nil
	}
	type commentDirective struct {
		startLine, endLine int
		startOff, endOff   int
		directive          IgnoreDirective
	}
	var directives []commentDirective
	standalone := make(map[int]bool)
	for _, cg := range syntax.Comments {
		for _, c := range cg.List {
			startPos := positions.PositionFor(c.Pos(), false)
			endPos := positions.PositionFor(c.End()-1, false)
			startOff := startPos.Offset
			endOff := positions.Offset(c.End())
			beforeOnlyWS := isLineWhitespaceBefore(data, startOff)
			afterOnlyWS := isLineWhitespaceAfter(data, endOff)
			if startPos.Line == endPos.Line {
				if beforeOnlyWS && afterOnlyWS {
					standalone[startPos.Line] = true
				}
			} else {
				if beforeOnlyWS {
					standalone[startPos.Line] = true
				}
				for ln := startPos.Line + 1; ln < endPos.Line; ln++ {
					standalone[ln] = true
				}
				if afterOnlyWS {
					standalone[endPos.Line] = true
				}
			}
			if directive, ok := parseIgnoreCommentText(c.Text); ok {
				directive.CommentLine = startPos.Line
				directives = append(directives, commentDirective{
					startLine: startPos.Line,
					endLine:   endPos.Line,
					startOff:  startOff,
					endOff:    endOff,
					directive: directive,
				})
			}
		}
	}
	if len(directives) == 0 {
		return nil
	}
	totalLines := positions.LineCount()
	ignored := make(map[int]IgnoreDirective, len(directives)*2)
	for _, d := range directives {
		if !isLineWhitespaceBefore(data, d.startOff) {
			mergeIgnoreDirective(ignored, d.startLine, d.directive)
			continue
		}
		mergeIgnoreDirective(ignored, d.startLine, d.directive)
		if d.endLine > d.startLine && !isLineWhitespaceAfter(data, d.endOff) {
			mergeIgnoreDirective(ignored, d.endLine, d.directive)
			continue
		}
		if d.startLine == d.endLine && !isLineWhitespaceAfter(data, d.endOff) {
			continue
		}
		targetLine := d.endLine + 1
		for targetLine <= totalLines && standalone[targetLine] {
			targetLine++
		}
		if targetLine <= totalLines {
			mergeIgnoreDirective(ignored, targetLine, d.directive)
		}
	}
	return ignored
}

func isLineWhitespaceBefore(data []byte, off int) bool {
	if off < 0 || off > len(data) {
		return false
	}
	i := off
	for i > 0 && data[i-1] != '\n' {
		i--
	}
	for _, b := range data[i:off] {
		if b != ' ' && b != '\t' {
			return false
		}
	}
	return true
}

func isLineWhitespaceAfter(data []byte, off int) bool {
	if off < 0 || off > len(data) {
		return false
	}
	for i := off; i < len(data) && data[i] != '\n'; i++ {
		if data[i] != ' ' && data[i] != '\t' && data[i] != '\r' {
			return false
		}
	}
	return true
}

func parseIgnoreCommentText(text string) (IgnoreDirective, bool) {
	var inner string
	switch {
	case strings.HasPrefix(text, "//"):
		inner = strings.TrimSpace(text[2:])
	case strings.HasPrefix(text, "/*") && strings.HasSuffix(text, "*/"):
		inner = strings.TrimSpace(text[2 : len(text)-2])
	default:
		return IgnoreDirective{}, false
	}
	rest, ok := strings.CutPrefix(inner, "tmt:ignore")
	if !ok {
		return IgnoreDirective{}, false
	}
	if rest == "" {
		return IgnoreDirective{All: true}, true
	}
	if rest[0] == '[' {
		closeIdx := strings.IndexByte(rest, ']')
		if closeIdx <= 1 {
			return IgnoreDirective{}, false
		}
		rawRules := strings.Split(rest[1:closeIdx], ",")
		rules := make(map[string]bool, len(rawRules))
		for _, r := range rawRules {
			r = strings.TrimSpace(r)
			if r == "" {
				return IgnoreDirective{}, false
			}
			rules[r] = true
		}
		after := rest[closeIdx+1:]
		if after == "" {
			return IgnoreDirective{Rules: rules}, true
		}
		if after[0] == ':' {
			return IgnoreDirective{Rules: rules, Reason: strings.TrimSpace(after[1:])}, true
		}
		if after[0] == ' ' || after[0] == '\t' || after[0] == '\n' || after[0] == '\r' {
			return IgnoreDirective{Rules: rules, Reason: strings.TrimSpace(after)}, true
		}
		return IgnoreDirective{}, false
	}
	if rest[0] == ':' {
		return IgnoreDirective{All: true, Reason: strings.TrimSpace(rest[1:])}, true
	}
	if rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r' {
		return IgnoreDirective{All: true, Reason: strings.TrimSpace(rest)}, true
	}
	return IgnoreDirective{}, false
}

func mergeIgnoreDirective(ignored map[int]IgnoreDirective, line int, incoming IgnoreDirective) {
	entry := IgnoreEntry{
		CommentLine: incoming.CommentLine,
		All:         incoming.All,
	}
	if len(incoming.Rules) != 0 {
		entry.Rules = make(map[string]bool, len(incoming.Rules))
		for r := range incoming.Rules {
			entry.Rules[r] = true
		}
	}
	existing, ok := ignored[line]
	if !ok {
		cloned := IgnoreDirective{
			All:         incoming.All,
			Reason:      incoming.Reason,
			CommentLine: incoming.CommentLine,
			Entries:     []IgnoreEntry{entry},
		}
		if len(incoming.Rules) != 0 {
			cloned.Rules = make(map[string]bool, len(incoming.Rules))
			for r := range incoming.Rules {
				cloned.Rules[r] = true
			}
		}
		ignored[line] = cloned
		return
	}
	existing.All = existing.All || incoming.All
	if existing.Reason == "" {
		existing.Reason = incoming.Reason
	}
	if existing.CommentLine == 0 {
		existing.CommentLine = incoming.CommentLine
	}
	existing.Entries = append(existing.Entries, entry)
	if len(incoming.Rules) != 0 {
		if existing.Rules == nil {
			existing.Rules = make(map[string]bool, len(incoming.Rules))
		}
		for r := range incoming.Rules {
			existing.Rules[r] = true
		}
	}
	ignored[line] = existing
}

func inUnsafePointerConversion(stack []ast.Node, info *types.Info) bool {
	if info == nil {
		return false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		call, ok := stack[i].(*ast.CallExpr)
		if !ok {
			continue
		}
		if typ := info.TypeOf(call); typ != nil && types.Identical(typ.Underlying(), types.Typ[types.UnsafePointer]) {
			return true
		}
	}
	return false
}

// FuncSpan describes the interior of a function body. Site IDs are assigned
// by the campaign after filtering, so Rewrite resolves the bounds there.
type FuncSpan struct {
	Start, End, Line, Column int
	MinSite, MaxSite         int
	Void, Skip               bool
}

func (f *File) collectFuncs(tree *ast.File, positions *token.File, info *types.Info) {
	for _, edit := range f.Edits {
		if s := edit.Site; s != nil && (s.Arith || s.Assign || s.Shift) && edit.ArithOp != 0 {
			s.WantMask |= 1 << edit.ArithOp
		}
	}
	starts := make([]int, len(f.Sites))
	for i, s := range f.Sites {
		starts[i] = s.Start
	}
	slices.Sort(starts)
	for _, decl := range tree.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		start, end := positions.Offset(fn.Body.Lbrace)+1, positions.Offset(fn.Body.Rbrace)
		i, _ := slices.BinarySearch(starts, start)
		if i == len(starts) || starts[i] >= end {
			continue
		}
		pos := positions.Position(fn.Body.Lbrace)
		span := FuncSpan{Start: start, End: end, Line: pos.Line, Column: pos.Column + 1, Void: fn.Type.Results.NumFields() == 0}
		body := f.Data[start:end]
		span.Skip = bytes.Contains(body, []byte("//line ")) || bytes.Contains(body, []byte("/*line "))
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.LabeledStmt, *ast.FuncLit:
				span.Skip = true
			case *ast.BranchStmt:
				span.Skip = span.Skip || stmt.Tok == token.GOTO
			}
			return !span.Skip
		})
		// Moving a short declaration into a nested block can shadow a parameter
		// or named result that was previously reassigned.
		for _, stmt := range fn.Body.List {
			if a, ok := stmt.(*ast.AssignStmt); ok && a.Tok == token.DEFINE {
				for _, lhs := range a.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name != "_" && info.Defs[id] == nil && info.Uses[id] != nil && info.Uses[id].Pos() < fn.Body.Lbrace {
						span.Skip = true
					}
				}
			}
		}
		f.Funcs = append(f.Funcs, span)
	}
}
