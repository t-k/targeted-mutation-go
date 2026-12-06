package campaign

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

// annotateFindingLikelyEquivalent annotates a single finding using in-memory
// target package snapshots (e.g. before persisting a verdict to a checkpoint journal).
func (s *session) annotateFindingLikelyEquivalent(f *Finding) {
	if f == nil || !isGapStatus(f.Status) || f.LikelyEquivalent != nil {
		return
	}
	single := []Finding{*f}
	annotateLikelyEquivalent(s.packages, s.rel, single)
	f.LikelyEquivalent = single[0].LikelyEquivalent
}

// annotateLikelyEquivalent attaches a LikelyEquivalent advisory (with a copy-pasteable
// @col-scoped tmt:ignore hint) to surviving gaps matching known near-equivalent patterns
// without silently auto-suppressing them.
func annotateLikelyEquivalent(packages []target.Package, rel func(string) string, findings []Finding) {
	if len(findings) == 0 {
		return
	}
	type parsedFile struct {
		fset *token.FileSet
		ast  *ast.File
		data []byte
	}
	type siteKey struct {
		file string
		line int
		col  int
	}
	files := make(map[string]*parsedFile)
	sitesByLoc := make(map[siteKey]*target.Site)
	for _, pkg := range packages {
		for _, f := range pkg.Files {
			key := rel(f.Path)
			for _, st := range f.Sites {
				if st != nil {
					sitesByLoc[siteKey{file: key, line: st.Line, col: st.Column}] = st
				}
			}
			if len(f.Data) == 0 {
				continue
			}
			if _, exists := files[key]; exists {
				continue
			}
			fset := token.NewFileSet()
			// Object resolution lets detectors confirm operand declarations.
			tree, err := parser.ParseFile(fset, f.Path, f.Data, 0)
			if err != nil {
				continue
			}
			files[key] = &parsedFile{fset: fset, ast: tree, data: f.Data}
		}
	}
	for i := range findings {
		f := &findings[i]
		if !isGapStatus(f.Status) || f.LikelyEquivalent != nil {
			continue
		}
		pf := files[f.File]
		if pf == nil {
			continue
		}
		st := sitesByLoc[siteKey{file: f.File, line: f.Line, col: f.Column}]
		reason, counterexample := detectLikelyEquivalent(pf.fset, pf.ast, pf.data, st, *f)
		if reason == "" {
			continue
		}
		sel := target.FormatIgnoreSelector(f.Rule, f.Column, f.Mutation)
		f.LikelyEquivalent = &LikelyEquivalent{
			Reason:         reason,
			Counterexample: counterexample,
			IgnoreHint:     fmt.Sprintf("// tmt:ignore[%s] %s", sel, reason),
		}
	}
}

func detectLikelyEquivalent(fset *token.FileSet, file *ast.File, data []byte, site *target.Site, f Finding) (reason, counterexample string) {
	switch f.Rule {
	case "rounding-mode":
		return detectHalfStepRounding(fset, file, data, f)
	case "threshold":
		if r, ce := detectDurationDefaultFallback(site, f); r != "" {
			return r, ce
		}
		if r, ce := detectHTTP1xxStatusCode(site, f); r != "" {
			return r, ce
		}
	case "boundary", "source-operator":
		if r, ce := detectZeroClampOrDiffGuard(fset, file, data, f); r != "" {
			return r, ce
		}
		if f.Rule == "boundary" {
			if r, ce := detectDurationDefaultFallback(site, f); r != "" {
				return r, ce
			}
			if r, ce := detectHTTP1xxStatusCode(site, f); r != "" {
				return r, ce
			}
		}
	}
	return "", ""
}

// detectDurationDefaultFallback detects `if d <= 0 { d = positiveConst }` (or `< 0`, `0 >= d`, `0 > d`)
// on time.Duration where the unobserved input-gap requires a ±1ns witness to distinguish from 0s.
func detectDurationDefaultFallback(site *target.Site, f Finding) (string, string) {
	if site == nil || !site.DurationDefaultFallback || f.Status != "input-gap" || f.Witness == nil {
		return "", ""
	}
	var label string
	switch f.Witness.Input {
	case "1":
		label = "1ns"
	case "-1":
		label = "-1ns"
	default:
		return "", ""
	}
	return fmt.Sprintf("time.Duration default fallback guard requires %s to distinguish from 0s", label),
		fmt.Sprintf("pass %s directly or test the duration normalizer in isolation", label)
}

// detectHTTP1xxStatusCode detects net/http.Client response StatusCode comparisons whose
// unobserved input-gap witness is an informational 1xx status code (100..199 except 101
// Switching Protocols), which Go's standard http.Transport skips per RFC 9110.
func detectHTTP1xxStatusCode(site *target.Site, f Finding) (string, string) {
	if site == nil || !site.HTTPClientStatusCode || f.Status != "input-gap" || f.Witness == nil {
		return "", ""
	}
	v, err := strconv.ParseInt(strings.TrimSpace(f.Witness.Input), 10, 64)
	if err != nil || v < 100 || v > 199 || v == 101 {
		return "", ""
	}
	return fmt.Sprintf("standard net/http.Transport skips 1xx informational responses (except 101), so StatusCode=%d is unreachable via http.Client/httptest", v),
		fmt.Sprintf("construct &http.Response{StatusCode: %d} directly or use a custom http.RoundTripper", v)
}

// detectHalfStepRounding detects math.Round / math.RoundToEven <-> math.Ceil on x * 0.5 or x / 2.
func detectHalfStepRounding(fset *token.FileSet, file *ast.File, data []byte, f Finding) (string, string) {
	mut := strings.TrimSpace(f.Mutation)
	var found string
	ast.Inspect(file, func(n ast.Node) bool {
		if found != "" || n == nil {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pos := fset.PositionFor(sel.Sel.Pos(), false)
		if pos.Line != f.Line || (f.Column > 0 && pos.Column != f.Column) {
			return true
		}
		orig := sel.Sel.Name
		// RoundToEven diverges from Ceil at odd integer half-steps (e.g. 1 * 0.5 = 0.5 -> RoundToEven=0, Ceil=1).
		isRoundCeilPair := (orig == "Round" && mut == "Ceil") || (orig == "Ceil" && mut == "Round")
		if !isRoundCeilPair {
			return false
		}
		// The equivalence only holds for non-negative integers, so the
		// operand must provably be one; otherwise the gap stays gating.
		if isHalfStepExpr(call.Args[0]) && halfStepOperandIsNonNegativeInteger(call.Args[0]) &&
			!packageRedeclaresHalfStepNames(fset.PositionFor(file.Pos(), false).Filename, file) {
			found = "half-step (* 0.5 or / 2) matches between Round and Ceil for non-negative integers"
		}
		return false
	})
	if found != "" {
		return found, "e.g. 2.25 * 0.5 = 1.125 (Round=1, Ceil=2) or negative values"
	}
	return "", ""
}

func isHalfStepExpr(expr ast.Expr) bool {
	bin, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok {
		return false
	}
	switch bin.Op {
	case token.MUL:
		return isLiteralFloat(bin.X, "0.5") || isLiteralFloat(bin.Y, "0.5")
	case token.QUO:
		return isLiteralFloat(bin.Y, "2") || isLiteralFloat(bin.Y, "2.0")
	}
	return false
}

// halfStepOperandIsNonNegativeInteger reports whether the scaled operand of a
// half-step expression is a float conversion of a provably non-negative
// integer (unsigned value, len/cap, or non-negative integer literal).
func halfStepOperandIsNonNegativeInteger(expr ast.Expr) bool {
	bin, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok {
		return false
	}
	switch bin.Op {
	case token.MUL:
		if isLiteralFloat(bin.X, "0.5") {
			return floatOfNonNegativeInteger(bin.Y)
		}
		return floatOfNonNegativeInteger(bin.X)
	case token.QUO:
		return floatOfNonNegativeInteger(bin.X)
	}
	return false
}

// packageRedeclaresHalfStepNames reports whether the predeclared names the
// half-step proof relies on (float64, len, uint, ...) may mean something else
// in this file: a package-level declaration in any file of the directory, or a
// dot import. Per-file object resolution cannot see either. Unreadable or
// unparsable files count as a redeclaration.
func packageRedeclaresHalfStepNames(filename string, file *ast.File) bool {
	names := func(name string) bool {
		return name == "float64" || name == "float32" || name == "len" || name == "cap" || unsignedTypeName(name)
	}
	redeclares := func(tree *ast.File) bool {
		for _, spec := range tree.Imports {
			if tree == file && spec.Name != nil && spec.Name.Name == "." {
				return true
			}
		}
		for _, decl := range tree.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && names(d.Name.Name) {
					return true
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch sp := spec.(type) {
					case *ast.TypeSpec:
						if names(sp.Name.Name) {
							return true
						}
					case *ast.ValueSpec:
						for _, id := range sp.Names {
							if names(id.Name) {
								return true
							}
						}
					}
				}
			}
		}
		return false
	}
	if redeclares(file) {
		return true
	}
	if filename == "" {
		return true
	}
	dir := filepath.Dir(filename)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || name == filepath.Base(filename) {
			continue
		}
		tree, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return true
		}
		if tree.Name.Name == file.Name.Name && redeclares(tree) {
			return true
		}
	}
	return false
}

func floatOfNonNegativeInteger(expr ast.Expr) bool {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || call.Ellipsis.IsValid() {
		return false
	}
	fun, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok || fun.Obj != nil || fun.Name != "float64" && fun.Name != "float32" {
		return false
	}
	return nonNegativeIntegerExpr(call.Args[0])
}

func nonNegativeIntegerExpr(expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		return e.Kind == token.INT
	case *ast.CallExpr:
		fun, ok := ast.Unparen(e.Fun).(*ast.Ident)
		if !ok || fun.Obj != nil || len(e.Args) != 1 || e.Ellipsis.IsValid() {
			return false
		}
		return fun.Name == "len" || fun.Name == "cap" || unsignedTypeName(fun.Name)
	case *ast.Ident:
		if e.Obj == nil || e.Obj.Kind != ast.Var {
			return false
		}
		var typ ast.Expr
		switch decl := e.Obj.Decl.(type) {
		case *ast.Field:
			typ = decl.Type
		case *ast.ValueSpec:
			typ = decl.Type
		}
		id, ok := typ.(*ast.Ident)
		return ok && id.Obj == nil && unsignedTypeName(id.Name)
	}
	return false
}

func unsignedTypeName(name string) bool {
	switch name {
	case "uint", "uint8", "uint16", "uint32", "uint64", "uintptr", "byte":
		return true
	}
	return false
}

func isLiteralFloat(expr ast.Expr, want string) bool {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	if !ok || (lit.Kind != token.FLOAT && lit.Kind != token.INT) {
		return false
	}
	return lit.Value == want
}

// detectZeroClampOrDiffGuard detects:
// 1) Zero-clamp guard: `if x <= 0 { return 0 }` (or `x < 0` / `x = 0`) where <= vs < agrees at x == 0.
// 2) Zero-difference guard: `if a <= b { return 0 }` followed by `a - b` without a non-zero offset.
func detectZeroClampOrDiffGuard(fset *token.FileSet, file *ast.File, data []byte, f Finding) (string, string) {
	if !isStrictLooseBoundarySwap(f) {
		return "", ""
	}
	var reason, counterexample string
	ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
		if reason != "" {
			return false
		}
		ifStmt, ok := n.(*ast.IfStmt)
		if !ok || ifStmt.Cond == nil || ifStmt.Else != nil || ifStmt.Init != nil {
			return true
		}
		cond, ok := ast.Unparen(ifStmt.Cond).(*ast.BinaryExpr)
		if !ok {
			return true
		}
		pos := fset.PositionFor(cond.OpPos, false)
		if pos.Line != f.Line {
			return true
		}
		if f.Column > 0 && pos.Column != f.Column {
			return true
		}
		if cond.Op != token.LEQ && cond.Op != token.LSS && cond.Op != token.GEQ && cond.Op != token.GTR {
			return true
		}
		// Check if body returns 0 or clamps LHS to 0.
		clampsZero := isSingleReturnZero(ifStmt.Body) || isSingleAssignZero(ifStmt.Body, cond.X)
		if !clampsZero {
			return true
		}
		// Case 1: Zero clamp (`if x <= 0 { return 0 }` or `if x < 0 { x = 0 }`).
		if isZeroLit(cond.Y) {
			if isSingleAssignZero(ifStmt.Body, cond.X) {
				reason = "zero-clamp guard yields 0 at equality under both < and <="
				return false
			}
			// For `if x <= 0 { return 0 }`, check if subsequent code in enclosing block returns x directly or uses x without non-zero offset.
			if block := enclosingBlock(stack); block != nil && !hasNonZeroOffsetAfterIf(block, ifStmt, cond.X, nil) {
				if returnsIdent(block, ifStmt, cond.X) {
					reason = "zero-clamp guard returns 0 at equality where fallthrough also returns 0"
					return false
				}
			}
		}
		// Case 2: Zero-difference guard (`if a <= b { return 0 }; return a - b` or `d := a - b; return d`).
		if isSingleReturnZero(ifStmt.Body) && !isZeroLit(cond.Y) {
			if block := enclosingBlock(stack); block != nil {
				if returnsZeroDiffAfterIf(block, ifStmt, cond.X, cond.Y) {
					reason = "zero-difference guard returns 0 at equality where subsequent subtraction also yields 0"
					counterexample = "for floating-point inputs, +/-Inf - +/-Inf yields NaN rather than 0"
					return false
				}
			}
		}
		return true
	})
	return reason, counterexample
}

func isStrictLooseBoundarySwap(f Finding) bool {
	expr := strings.TrimSpace(f.Expression)
	mut := strings.TrimSpace(f.Mutation)
	if f.Rule == "source-operator" {
		return (expr == "<=" && mut == "<") || (expr == "<" && mut == "<=") ||
			(expr == ">=" && mut == ">") || (expr == ">" && mut == ">=")
	}
	if f.Rule == "boundary" {
		return (strings.Contains(expr, "<=") && strings.Contains(mut, "<") && !strings.Contains(mut, "<=")) ||
			(strings.Contains(expr, "<") && !strings.Contains(expr, "<=") && strings.Contains(mut, "<=")) ||
			(strings.Contains(expr, ">=") && strings.Contains(mut, ">") && !strings.Contains(mut, ">=")) ||
			(strings.Contains(expr, ">") && !strings.Contains(expr, ">=") && strings.Contains(mut, ">="))
	}
	return false
}

func isZeroLit(expr ast.Expr) bool {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	if !ok {
		return false
	}
	return (lit.Kind == token.INT && lit.Value == "0") || (lit.Kind == token.FLOAT && (lit.Value == "0.0" || lit.Value == "0."))
}

func isSingleReturnZero(body *ast.BlockStmt) bool {
	if body == nil || len(body.List) != 1 {
		return false
	}
	ret, ok := body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	return isZeroLit(ret.Results[0])
}

func isSingleAssignZero(body *ast.BlockStmt, lhs ast.Expr) bool {
	if body == nil || len(body.List) != 1 {
		return false
	}
	assign, ok := body.List[0].(*ast.AssignStmt)
	if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
		return false
	}
	return sameIdent(assign.Lhs[0], lhs) && isZeroLit(assign.Rhs[0])
}

func sameIdent(a, b ast.Expr) bool {
	ia, okA := ast.Unparen(a).(*ast.Ident)
	ib, okB := ast.Unparen(b).(*ast.Ident)
	return okA && okB && ia.Name == ib.Name
}

func enclosingBlock(stack []ast.Node) *ast.BlockStmt {
	for i := len(stack) - 1; i >= 0; i-- {
		if b, ok := stack[i].(*ast.BlockStmt); ok {
			return b
		}
	}
	return nil
}

func stmtsAfterIf(block *ast.BlockStmt, ifStmt *ast.IfStmt) []ast.Stmt {
	for i, st := range block.List {
		if st == ifStmt && i+1 < len(block.List) {
			return block.List[i+1:]
		}
	}
	return nil
}

func returnsIdent(block *ast.BlockStmt, ifStmt *ast.IfStmt, x ast.Expr) bool {
	after := stmtsAfterIf(block, ifStmt)
	if len(after) == 0 {
		return false
	}
	ret, ok := after[0].(*ast.ReturnStmt)
	return ok && len(ret.Results) == 1 && sameIdent(ret.Results[0], x)
}

func isDiffExpr(expr, a, b ast.Expr) bool {
	bin, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok || bin.Op != token.SUB {
		return false
	}
	return (sameIdent(bin.X, a) && sameIdent(bin.Y, b)) || (sameIdent(bin.X, b) && sameIdent(bin.Y, a))
}

// returnsZeroDiffAfterIf verifies that the fallthrough path immediately after ifStmt
// directly returns (a - b) / (b - a), either as `return a - b` or `d := a - b; return d`,
// ensuring that equality truly returns 0 (excluding offsets like `d + offset` or unrelated returns).
func returnsZeroDiffAfterIf(block *ast.BlockStmt, ifStmt *ast.IfStmt, a, b ast.Expr) bool {
	after := stmtsAfterIf(block, ifStmt)
	if len(after) == 0 {
		return false
	}
	if ret, ok := after[0].(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
		return isDiffExpr(ret.Results[0], a, b)
	}
	if len(after) >= 2 {
		assign, ok1 := after[0].(*ast.AssignStmt)
		ret, ok2 := after[1].(*ast.ReturnStmt)
		if ok1 && ok2 && (assign.Tok == token.DEFINE || assign.Tok == token.ASSIGN) &&
			len(assign.Lhs) == 1 && len(assign.Rhs) == 1 && len(ret.Results) == 1 {
			if isDiffExpr(assign.Rhs[0], a, b) && sameIdent(assign.Lhs[0], ret.Results[0]) {
				return true
			}
		}
	}
	return false
}

// hasNonZeroOffsetAfterIf guards against false positives such as:
// `if a <= b { return 0 }; d := a - b; return d + 1` where equality yields 1 != 0.
func hasNonZeroOffsetAfterIf(block *ast.BlockStmt, ifStmt *ast.IfStmt, a, b ast.Expr) bool {
	after := stmtsAfterIf(block, ifStmt)
	hasOffset := false
	for _, st := range after {
		ast.Inspect(st, func(n ast.Node) bool {
			if hasOffset || n == nil {
				return false
			}
			bin, ok := n.(*ast.BinaryExpr)
			if !ok || (bin.Op != token.ADD && bin.Op != token.SUB) {
				return true
			}
			// Ignore the primary (a - b) / (b - a) subtraction itself.
			if b != nil && bin.Op == token.SUB &&
				((sameIdent(bin.X, a) && sameIdent(bin.Y, b)) || (sameIdent(bin.X, b) && sameIdent(bin.Y, a))) {
				return true
			}
			if isNonZeroNumericLit(bin.X) || isNonZeroNumericLit(bin.Y) {
				hasOffset = true
				return false
			}
			return true
		})
	}
	return hasOffset
}

func isNonZeroNumericLit(expr ast.Expr) bool {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	if !ok || (lit.Kind != token.INT && lit.Kind != token.FLOAT) {
		return false
	}
	return !isZeroLit(expr)
}
