package target

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

type semanticCallee struct {
	name      *ast.Ident
	qualified bool
	function  *types.Func
}

func (e *sourceEdits) semanticCall(call *ast.CallExpr, ancestors []ast.Node) {
	if e.rawSource {
		return
	}
	expr := ast.Unparen(call.Fun)
	switch index := expr.(type) {
	case *ast.IndexExpr:
		expr = ast.Unparen(index.X)
	case *ast.IndexListExpr:
		expr = ast.Unparen(index.X)
	}
	info := e.pkg.TypesInfo
	var callee semanticCallee
	switch fn := expr.(type) {
	case *ast.Ident:
		if (fn.Name == "min" || fn.Name == "max") && e.builtin(fn, fn.Name) {
			// The unary forms are equivalent, and a different constant result
			// may overflow an enclosing conversion.
			if len(call.Args) > 1 && info.Types[call].Value == nil {
				e.swapExtreme(call, semanticCallee{name: fn}, otherName(fn.Name, "min", "max"), ancestors)
			}
			return
		}
		callee.name = fn
	case *ast.SelectorExpr:
		qualifier, ok := fn.X.(*ast.Ident)
		if !ok {
			return
		}
		if _, ok := info.Uses[qualifier].(*types.PkgName); !ok {
			return
		}
		callee = semanticCallee{name: fn.Sel, qualified: true}
	default:
		return
	}
	callee.function, _ = info.Uses[callee.name].(*types.Func)
	if callee.function == nil || callee.function.Pkg() == nil {
		return
	}
	name := callee.name.Name
	path := callee.function.Pkg().Path()
	if e.targeted && !strings.Contains(name, "Min") && !strings.Contains(name, "Max") && !isSort(path, name) {
		return
	}
	switch path {
	case "sort":
		if isSort(path, name) {
			e.sortOrder(call, callee, ancestors)
		}
	case "math":
		switch name {
		case "Min", "Max":
			e.swapExtreme(call, callee, otherName(name, "Min", "Max"), ancestors)
		case "Floor", "Ceil", "Round", "RoundToEven", "Trunc":
			nonNegArg := len(call.Args) == 1 && e.isNonNegativeFloatExpr(call.Args[0], enclosingFunction(ancestors))
			for _, alternative := range []string{"Floor", "Ceil", "Round", "RoundToEven", "Trunc"} {
				if alternative == name {
					continue
				}
				if nonNegArg && ((name == "Floor" && alternative == "Trunc") || (name == "Trunc" && alternative == "Floor")) {
					e.recordAutoSuppressed(callee.name.Pos(), "rounding-mode", "", alternative, "math", "non-negative argument makes Floor and Trunc equivalent")
					continue
				}
				e.swapSemanticName(callee, alternative, "rounding-mode")
			}
		}
	case "strings", "bytes":
		e.semanticTextCall(call, callee)
	case "slices":
		switch name {
		case "Sort", "SortFunc", "SortStableFunc":
			e.sortOrder(call, callee, ancestors)
		case "Min", "Max":
			e.swapExtreme(call, callee, otherName(name, "Min", "Max"), ancestors)
		case "MinFunc", "MaxFunc":
			e.swapExtreme(call, callee, otherName(name, "MinFunc", "MaxFunc"), ancestors)
		case "Contains", "Index":
			if len(call.Args) == 2 {
				e.pruneLiteralSlice(call.Args[0])
			}
		}
	}
}

func (e *sourceEdits) semanticTextCall(call *ast.CallExpr, callee semanticCallee) {
	name := callee.name.Name
	switch name {
	case "HasPrefix", "HasSuffix":
		e.swapSemanticName(callee, "Contains", "affix-contains")
	case "TrimPrefix", "TrimSuffix":
		e.swapSemanticName(callee, otherName(name, "TrimPrefix", "TrimSuffix"), "affix-end")
	case "CutPrefix", "CutSuffix":
		e.swapSemanticName(callee, otherName(name, "CutPrefix", "CutSuffix"), "affix-end")
	case "Index", "LastIndex":
		e.swapSemanticName(callee, otherName(name, "Index", "LastIndex"), "search-direction")
	case "IndexByte", "LastIndexByte":
		e.swapSemanticName(callee, otherName(name, "IndexByte", "LastIndexByte"), "search-direction")
	case "IndexAny", "LastIndexAny":
		e.swapSemanticName(callee, otherName(name, "IndexAny", "LastIndexAny"), "search-direction")
	case "Replace", "ReplaceAll":
		e.changeReplacementCount(call, callee)
	}
}

func otherName(name, first, second string) string {
	if name == first {
		return second
	}
	return first
}

func (e *sourceEdits) canNameAlternative(callee semanticCallee, name string) bool {
	if callee.function == nil {
		return e.nameAvailable(callee.name.Pos(), name)
	}
	alternative, ok := callee.function.Pkg().Scope().Lookup(name).(*types.Func)
	if !ok {
		return false
	}
	if callee.qualified {
		return true
	}
	// A dot import can be shadowed independently at either name.
	scope := e.pkg.Types.Scope().Innermost(callee.name.Pos())
	if scope == nil {
		return false
	}
	_, visible := scope.LookupParent(name, callee.name.Pos())
	return visible == alternative
}

func (e *sourceEdits) swapSemanticName(callee semanticCallee, name, rule string) *Edit {
	if !e.canNameAlternative(callee, name) {
		return nil
	}
	edit := e.replace(callee.name, rule, name)
	if edit != nil && callee.function != nil && callee.function.Pkg() != nil {
		edit.PkgQualifier = callee.function.Pkg().Name()
	}
	return edit
}

func (e *sourceEdits) swapExtreme(call *ast.CallExpr, callee semanticCallee, name string, ancestors []ast.Node) {
	e.wrapExtreme(e.swapSemanticName(callee, name, "min-max"), call, callee, name, ancestors)
}

func isSort(path, name string) bool {
	switch path {
	case "sort":
		return slices.Contains([]string{"Sort", "Stable", "Slice", "SliceStable", "Ints", "Strings", "Float64s"}, name)
	case "slices":
		return slices.Contains([]string{"Sort", "SortFunc", "SortStableFunc"}, name)
	}
	return false
}

func (e *sourceEdits) changeReplacementCount(call *ast.CallExpr, callee semanticCallee) {
	const rule = "replacement-count"
	name := otherName(callee.name.Name, "Replace", "ReplaceAll")
	if name == "ReplaceAll" {
		if len(call.Args) != 4 {
			return
		}
		// Dropping a constant expression could remove the sole use of an import.
		count, ok := call.Args[3].(*ast.BasicLit)
		if !ok || count.Kind != token.INT || !e.isIntegerConstant(count, 1) {
			return
		}
	} else if len(call.Args) != 3 {
		return
	}
	if !e.canNameAlternative(callee, name) {
		return
	}
	offset := e.positions.Offset
	start, end := offset(call.Pos()), offset(call.End())
	nameStart, nameEnd := offset(callee.name.Pos()), offset(callee.name.End())
	argsEnd := offset(call.Args[2].End())
	data := e.file.Data
	prefix := string(data[start:nameStart]) + name + string(data[nameEnd:argsEnd])
	if name == "ReplaceAll" {
		e.replace(call, rule, prefix+")")
	} else {
		e.replace(call, rule, prefix+", 1"+string(data[argsEnd:end]))
	}
}

func (e *sourceEdits) pruneLiteralSlice(argument ast.Expr) {
	literal, ok := ast.Unparen(argument).(*ast.CompositeLit)
	if !ok || literal.Type == nil || len(literal.Elts) < 2 || len(literal.Elts) > 8 {
		return
	}
	info := e.pkg.TypesInfo
	typ := info.TypeOf(literal)
	if typ == nil {
		return
	}
	slice, ok := typ.Underlying().(*types.Slice)
	if !ok {
		return
	}
	if _, ok := slice.Elem().Underlying().(*types.Basic); !ok {
		return
	}
	var values []string
	unique := make(map[string]bool)
	for _, element := range literal.Elts {
		if !e.scalarLiteral(element) {
			return
		}
		value := info.Types[element].Value
		if value == nil {
			return
		}
		key := value.ExactString()
		if unique[key] {
			return
		}
		unique[key] = true
		values = append(values, e.text(element))
	}
	for i := range values {
		remaining := append(append(make([]string, 0, len(values)-1), values[:i]...), values[i+1:]...)
		e.replace(literal, "slice-element-remove", e.text(literal.Type)+"{"+strings.Join(remaining, ", ")+"}")
	}
}

func (e *sourceEdits) scalarLiteral(expr ast.Expr) bool {
	switch element := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		return true
	case *ast.UnaryExpr:
		_, ok := ast.Unparen(element.X).(*ast.BasicLit)
		return ok && (element.Op == token.ADD || element.Op == token.SUB)
	case *ast.Ident:
		return (element.Name == "true" || element.Name == "false") && e.builtin(element, element.Name)
	}
	return false
}

func (e *sourceEdits) isIntegerConstant(expr ast.Expr, want int64) bool {
	value := e.pkg.TypesInfo.Types[expr].Value
	if value == nil {
		return false
	}
	got, exact := constant.Int64Val(constant.ToInt(value))
	return exact && got == want
}

func (e *sourceEdits) integerRounding(expr *ast.BinaryExpr) {
	if e.rawSource || expr.Op != token.QUO {
		return
	}
	product, ok := ast.Unparen(expr.X).(*ast.BinaryExpr)
	if !ok || product.Op != token.MUL {
		return
	}
	value := e.pkg.TypesInfo.Types[expr]
	if value.Type == nil || value.Value != nil {
		return
	}
	basic, ok := value.Type.Underlying().(*types.Basic)
	if !ok || basic.Info()&types.IsInteger == 0 {
		return
	}
	// Dividing by ±1 is identity or negation modulo the type width, including
	// the most-negative signed value divided by -1. A zero product is also
	// zero after either reorder, and every form still divides by the divisor.
	if e.isIntegerConstant(expr.Y, 1) || e.isIntegerConstant(expr.Y, -1) ||
		e.isIntegerConstant(product.X, 0) || e.isIntegerConstant(product.Y, 0) {
		return
	}
	for _, arg := range []ast.Expr{product.X, product.Y, expr.Y} {
		switch ast.Unparen(arg).(type) {
		case *ast.Ident, *ast.BasicLit:
		default:
			if !e.scalarLiteral(arg) {
				return
			}
		}
	}
	divide := func(left, right ast.Expr) *ast.BinaryExpr {
		return &ast.BinaryExpr{X: left, Y: right, Op: token.QUO, OpPos: expr.OpPos}
	}
	multiply := func(left, right ast.Expr) *ast.BinaryExpr {
		return &ast.BinaryExpr{X: left, Y: right, Op: token.MUL, OpPos: product.OpPos}
	}
	left, right, divisor := e.text(product.X), e.text(product.Y), e.text(expr.Y)
	alternatives := []struct {
		expression *ast.BinaryExpr
		source     string
		multiplier ast.Expr
	}{
		{multiply(divide(product.X, expr.Y), product.Y), "((" + left + " / " + divisor + ") * " + right + ")", product.Y},
		{multiply(product.X, divide(product.Y, expr.Y)), "(" + left + " * (" + right + " / " + divisor + "))", product.X},
	}
	for _, candidate := range alternatives {
		if e.isIntegerConstant(candidate.multiplier, 1) {
			continue
		}
		info := &types.Info{Types: make(map[ast.Expr]types.TypeAndValue)}
		if err := types.CheckExpr(e.pkg.Fset, e.pkg.Types, expr.Pos(), candidate.expression, info); err == nil &&
			types.Identical(info.TypeOf(candidate.expression), value.Type) {
			e.replace(expr, "integer-rounding-order", candidate.source)
		}
	}
}

func enclosingFunction(ancestors []ast.Node) ast.Node {
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch fn := ancestors[i].(type) {
		case *ast.FuncDecl:
			return fn
		case *ast.FuncLit:
			return fn
		}
	}
	return nil
}

func (e *sourceEdits) isNonNegativeFloatExpr(expr ast.Expr, fn ast.Node) bool {
	if e.pkg == nil || e.pkg.TypesInfo == nil {
		return false
	}
	return e.isNonNegativeExpr(expr, fn, make(map[*types.Var]bool))
}

func (e *sourceEdits) isNonNegativeExpr(expr ast.Expr, fn ast.Node, visited map[*types.Var]bool) bool {
	if expr == nil {
		return false
	}
	expr = ast.Unparen(expr)
	info := e.pkg.TypesInfo
	if tv, ok := info.Types[expr]; ok {
		if tv.Value != nil {
			return constant.Sign(tv.Value) >= 0
		}
		if tv.Type != nil {
			if basic, ok := tv.Type.Underlying().(*types.Basic); ok && basic.Info()&types.IsUnsigned != 0 {
				return true
			}
		}
	}
	switch n := expr.(type) {
	case *ast.UnaryExpr:
		if n.Op == token.ADD {
			return e.isNonNegativeExpr(n.X, fn, visited)
		}
		return false
	case *ast.BinaryExpr:
		// Only propagate +, *, / on floating-point or unsigned types so signed integer overflow cannot wrap negative.
		tv, ok := info.Types[n]
		if !ok || tv.Type == nil {
			return false
		}
		basic, ok := tv.Type.Underlying().(*types.Basic)
		if !ok || (basic.Info()&types.IsFloat == 0 && basic.Info()&types.IsUnsigned == 0) {
			return false
		}
		switch n.Op {
		case token.ADD, token.MUL:
			return e.isNonNegativeExpr(n.X, fn, visited) && e.isNonNegativeExpr(n.Y, fn, visited)
		case token.QUO:
			if !e.isNonNegativeExpr(n.X, fn, visited) {
				return false
			}
			// Require a strictly positive constant divisor to avoid division by -0.0 yielding -Inf.
			if ytv, ok := info.Types[n.Y]; ok && ytv.Value != nil && constant.Sign(ytv.Value) > 0 {
				return true
			}
			return false
		}
		return false
	case *ast.CallExpr:
		if len(n.Args) == 1 && info.Types[n.Fun].IsType() {
			dstType := info.Types[n.Fun].Type
			if dstType == nil {
				return false
			}
			dstBasic, ok := dstType.Underlying().(*types.Basic)
			if !ok || (dstBasic.Info()&types.IsFloat == 0 && dstBasic.Info()&types.IsUnsigned == 0) {
				// Reject conversions to signed integers (e.g., int8(uint8(255)) == -1).
				return false
			}
			return e.isNonNegativeExpr(n.Args[0], fn, visited)
		}
		switch fun := ast.Unparen(n.Fun).(type) {
		case *ast.Ident:
			if b, ok := info.Uses[fun].(*types.Builtin); ok && (b.Name() == "len" || b.Name() == "cap") {
				return true
			}
			if fnObj, ok := info.Uses[fun].(*types.Func); ok && isNonNegativeMathFunc(fnObj) {
				return true
			}
		case *ast.SelectorExpr:
			if fnObj, ok := info.Uses[fun.Sel].(*types.Func); ok && isNonNegativeMathFunc(fnObj) {
				return true
			}
		}
		return false
	case *ast.Ident:
		v, ok := info.Uses[n].(*types.Var)
		if !ok || v == nil || visited[v] || fn == nil {
			return false
		}
		visited[v] = true
		defer delete(visited, v)
		initExpr, ok := e.immutableLocalInit(v, fn)
		if !ok {
			return false
		}
		if initExpr == nil {
			// Zero-initialized immutable local variable (0 or 0.0) is non-negative.
			return true
		}
		return e.isNonNegativeExpr(initExpr, fn, visited)
	}
	return false
}

func isNonNegativeMathFunc(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "math" {
		return false
	}
	switch fn.Name() {
	case "Abs", "Sqrt", "Exp", "Exp2", "Hypot":
		return true
	}
	return false
}

// immutableLocalInit returns the single initializer expression for a local variable
// declared inside fn that is never reassigned, incremented, decremented, address-taken,
// or bound as a parameter/receiver/range variable.
func (e *sourceEdits) immutableLocalInit(target *types.Var, fn ast.Node) (ast.Expr, bool) {
	info := e.pkg.TypesInfo
	// Reject parameters, receivers, and named result parameters.
	var funcType *ast.FuncType
	var body *ast.BlockStmt
	switch f := fn.(type) {
	case *ast.FuncDecl:
		funcType = f.Type
		body = f.Body
		if f.Recv != nil {
			for _, field := range f.Recv.List {
				for _, name := range field.Names {
					if info.Defs[name] == target {
						return nil, false
					}
				}
			}
		}
	case *ast.FuncLit:
		funcType = f.Type
		body = f.Body
	}
	if body == nil {
		return nil, false
	}
	if funcType != nil {
		for _, fl := range []*ast.FieldList{funcType.Params, funcType.Results} {
			if fl == nil {
				continue
			}
			for _, field := range fl.List {
				for _, name := range field.Names {
					if info.Defs[name] == target {
						return nil, false
					}
				}
			}
		}
	}
	var initExpr ast.Expr
	foundDef := false
	mutated := false
	ast.Inspect(body, func(node ast.Node) bool {
		if mutated || node == nil {
			return false
		}
		switch n := node.(type) {
		case *ast.RangeStmt:
			for _, lhs := range []ast.Expr{n.Key, n.Value} {
				if lhs == nil {
					continue
				}
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && (info.Defs[id] == target || info.Uses[id] == target) {
					mutated = true
					return false
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				id, ok := ast.Unparen(lhs).(*ast.Ident)
				if !ok {
					continue
				}
				if n.Tok == token.DEFINE && info.Defs[id] == target {
					if foundDef || len(n.Rhs) != len(n.Lhs) {
						mutated = true
						return false
					}
					foundDef = true
					initExpr = n.Rhs[i]
				} else if info.Uses[id] == target {
					mutated = true
					return false
				}
			}
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if info.Defs[name] == target {
					if foundDef {
						mutated = true
						return false
					}
					if len(n.Values) == 0 {
						foundDef = true
						initExpr = nil
					} else if len(n.Values) == len(n.Names) {
						foundDef = true
						initExpr = n.Values[i]
					} else {
						mutated = true
						return false
					}
				}
			}
		case *ast.IncDecStmt:
			if id, ok := ast.Unparen(n.X).(*ast.Ident); ok && info.Uses[id] == target {
				mutated = true
				return false
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				if id, ok := ast.Unparen(n.X).(*ast.Ident); ok && info.Uses[id] == target {
					mutated = true
					return false
				}
			}
		case *ast.SelectorExpr:
			if id, ok := ast.Unparen(n.X).(*ast.Ident); ok && info.Uses[id] == target {
				if sel, ok := info.Selections[n]; ok && sel.Kind() == types.MethodVal {
					if sig, ok := sel.Obj().Type().(*types.Signature); ok && sig.Recv() != nil {
						if _, isPtr := sig.Recv().Type().(*types.Pointer); isPtr {
							mutated = true
							return false
						}
					}
				}
			}
		}
		return true
	})
	if !foundDef || mutated {
		return nil, false
	}
	return initExpr, true
}
