package target

import (
	"bytes"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"go/version"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Placeholders in Site.WrapBefore and Site.WrapAfter for the name prefix of the
// probes and for the site ID. Neither can be part of a Go expression.
const (
	probeName = "\x01"
	probeSite = "\x02"
)

// Categories split source-operator and operator-grouping by operator family.
const (
	categoryComparison = "comparison"
	categoryLogical    = "logical"
	categoryArithmetic = "arithmetic"
	categoryBitwise    = "bitwise"
)

// OperatorCategories lists the categories of the operator rules.
var OperatorCategories = []string{categoryArithmetic, categoryBitwise, categoryComparison, categoryLogical}

func operatorCategory(op token.Token) string {
	switch op {
	case token.LAND, token.LOR:
		return categoryLogical
	case token.ADD, token.SUB, token.MUL, token.QUO, token.REM,
		token.ADD_ASSIGN, token.SUB_ASSIGN, token.MUL_ASSIGN, token.QUO_ASSIGN, token.REM_ASSIGN:
		return categoryArithmetic
	case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
		return categoryComparison
	}
	return categoryBitwise
}

// discoverTargetedEdits finds the edits of the default profile. They are a
// selection of what discoverSourceEdits finds, with the same rules and texts,
// so that a mutant has one ID in both profiles.
func discoverTargetedEdits(file *File, tree *ast.File, positions *token.File, pkg *packages.Package, scope Scope, probes bool, testDecls map[string]bool) {
	edits := newSourceEdits(file, positions, pkg, scope, false, probes, testDecls)
	edits.targeted = true
	ast.PreorderStack(tree, nil, edits.visitTargeted)
}

func (e *sourceEdits) visitTargeted(node ast.Node, ancestors []ast.Node) bool {
	if !e.inScope(node.Pos(), node.End()) {
		return false
	}
	switch n := node.(type) {
	case *ast.ImportSpec:
		return false
	case *ast.BinaryExpr:
		e.binary(n, ancestors)
	case *ast.UnaryExpr:
		if n.Op == token.NOT {
			e.unary(n)
		}
	case *ast.AssignStmt:
		e.assign(n, ancestors)
	case *ast.IfStmt:
		if e.isPlainCondition(n.Cond) {
			e.negateCondition(n.Cond)
		}
		e.guard(n, ancestors)
	case *ast.ReturnStmt:
		e.returns(n, ancestors)
	case *ast.IndexExpr:
		e.sequenceIndex(n, ancestors)
	case *ast.SliceExpr:
		e.sequenceSlice(n, ancestors)
	case *ast.CallExpr:
		if e.discardsOperand(n) {
			return false
		}
		e.semanticCall(n, ancestors)
	}
	return true
}

// discardsOperand reports whether call is a constant that depends only on the
// type of its operand, as in len([1]int{xs[0]}). Go does not evaluate that
// operand, and len is no longer constant with a function call in it.
func (e *sourceEdits) discardsOperand(call *ast.CallExpr) bool {
	if e.rawSource || e.pkg.TypesInfo.Types[call].Value == nil {
		return false
	}
	var name *ast.Ident
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		name = fun
	case *ast.SelectorExpr:
		name = fun.Sel
	default:
		return false
	}
	builtin, ok := e.pkg.TypesInfo.Uses[name].(*types.Builtin)
	return ok && slices.Contains([]string{"len", "cap", "Sizeof", "Alignof", "Offsetof"}, builtin.Name())
}

// isPlainCondition reports whether no operator rule covers the condition.
func (e *sourceEdits) isPlainCondition(expr ast.Expr) bool {
	if e.pkg.TypesInfo.Types[expr].Value != nil {
		return false
	}
	switch c := ast.Unparen(expr).(type) {
	case *ast.BinaryExpr:
		return false
	case *ast.UnaryExpr:
		return c.Op != token.NOT
	}
	return true
}

// targetsOperator selects the replacements of an operator that belong to the
// default profile.
func (e *sourceEdits) targetsOperator(n *ast.BinaryExpr, replacement token.Token, site *Site, ancestors []ast.Node) bool {
	switch operatorCategory(n.Op) {
	case categoryLogical:
		return true
	case categoryArithmetic:
		return replacement == counterpart(n.Op) && hasNumber(e.pkg.TypesInfo.TypeOf(n)) &&
			!e.neutralOperand(n.Op, n.X, n.Y) && !e.usesIota(n) && !e.sizesOnly(n, ancestors) && !e.isTableEntry(n, ancestors)
	case categoryComparison:
		if site != nil && !site.IsSchemata() && !site.String || e.pkg.TypesInfo.Types[n].Value != nil {
			return false // the comparison rules judge it
		}
		original, other := operator(n.Op), operator(replacement)
		if other == original.Negate() {
			_, generic := types.Unalias(e.pkg.TypesInfo.TypeOf(n.X)).(*types.TypeParam)
			return n.Op == token.EQL || n.Op == token.NEQ || generic || !hasFloatType(e.pkg.TypesInfo.TypeOf(n.X))
		}
		return site != nil && site.String && other == original.Boundary()
	}
	return false
}

func counterpart(op token.Token) token.Token {
	switch op {
	case token.ADD:
		return token.SUB
	case token.SUB:
		return token.ADD
	case token.MUL:
		return token.QUO
	case token.QUO, token.REM:
		return token.MUL
	case token.ADD_ASSIGN:
		return token.SUB_ASSIGN
	case token.SUB_ASSIGN:
		return token.ADD_ASSIGN
	case token.MUL_ASSIGN:
		return token.QUO_ASSIGN
	case token.QUO_ASSIGN, token.REM_ASSIGN:
		return token.MUL_ASSIGN
	}
	return token.ILLEGAL
}

// hasNumber also accepts untyped constants, unlike hasNumberType.
func hasNumber(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if basic, ok := typ.Underlying().(*types.Basic); ok {
		return basic.Info()&(types.IsInteger|types.IsFloat) != 0
	}
	return hasNumberType(typ)
}

// neutralOperand reports whether the operator and its counterpart give the
// same result because of a constant operand, as in x + 0 and x * 1.
func (e *sourceEdits) neutralOperand(op token.Token, x, y ast.Expr) bool {
	switch op {
	case token.ADD, token.SUB, token.ADD_ASSIGN, token.SUB_ASSIGN:
		// A float can be -0, and -0 + 0 is 0 while -0 - 0 is -0.
		return e.isNumericConstant(y, 0) && (e.pkg.TypesInfo.Types[x].Value != nil || !hasFloatType(e.pkg.TypesInfo.TypeOf(x)))
	case token.MUL, token.QUO, token.MUL_ASSIGN, token.QUO_ASSIGN:
		// 0 * y and 0 / y differ if y can be zero, infinite or NaN.
		return e.isNumericConstant(y, 1) || e.isNumericConstant(y, -1) ||
			e.isNumericConstant(x, 0) && e.pkg.TypesInfo.Types[y].Value != nil && !e.isNumericConstant(y, 0)
	}
	return false
}

func (e *sourceEdits) isNumericConstant(expr ast.Expr, want int64) bool {
	value := e.pkg.TypesInfo.Types[expr].Value
	return value != nil && (value.Kind() == constant.Int || value.Kind() == constant.Float) &&
		constant.Compare(value, token.EQL, constant.MakeInt64(want))
}

// usesIota reports whether the expression numbers constants. Which numbers
// they get seldom matters.
func (e *sourceEdits) usesIota(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(node ast.Node) bool {
		if id, ok := node.(*ast.Ident); ok && id.Name == "iota" && e.builtin(id, "iota") {
			found = true
		}
		return !found
	})
	return found
}

// isTableEntry reports whether n is a constant in the literal of an array, slice,
// or map. Each one takes a compilation, and generated tables hold thousands.
func (e *sourceEdits) isTableEntry(n ast.Expr, ancestors []ast.Node) bool {
	if e.pkg.TypesInfo.Types[n].Value == nil {
		return false
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch parent := ancestors[i].(type) {
		case *ast.CompositeLit:
			if typ := e.pkg.TypesInfo.TypeOf(parent); typ != nil {
				if _, isStruct := typ.Underlying().(*types.Struct); !isStruct {
					return true
				}
			}
		case ast.Stmt:
			return false
		}
	}
	return false
}

// sizesOnly reports whether n is only a capacity, which tests seldom look at, or
// the index len(xs)-1, whose counterpart len(xs)+1 is out of range.
func (e *sourceEdits) sizesOnly(n *ast.BinaryExpr, ancestors []ast.Node) bool {
	child := ast.Node(n)
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch parent := ancestors[i].(type) {
		case *ast.ParenExpr:
			child = parent
			continue
		case *ast.BinaryExpr:
			child = parent
			continue
		case *ast.IndexExpr:
			return parent.Index == child && child == ast.Node(n) && e.isBelowLength(n)
		case *ast.SliceExpr:
			return parent.X != child && child == ast.Node(n) && e.isBelowLength(n)
		case *ast.CallExpr:
			id, ok := ast.Unparen(parent.Fun).(*ast.Ident)
			if !ok || !e.builtin(id, "make") {
				return false
			}
			if len(parent.Args) == 3 {
				return parent.Args[2] == child
			}
			_, isMap := e.pkg.TypesInfo.TypeOf(parent).Underlying().(*types.Map)
			return isMap && len(parent.Args) == 2 && parent.Args[1] == child
		}
		return false
	}
	return false
}

func (e *sourceEdits) isBelowLength(n *ast.BinaryExpr) bool {
	call, ok := ast.Unparen(n.X).(*ast.CallExpr)
	return ok && n.Op == token.SUB && isLenOrCap(call, e.pkg.TypesInfo) && e.isNumericConstant(n.Y, 1)
}

// targetsAssignment is targetsOperator for x op= y. The step of a for loop is
// left out: its counterpart mostly loops until the time limit.
func (e *sourceEdits) targetsAssignment(n *ast.AssignStmt, replacement token.Token, ancestors []ast.Node) bool {
	if len(n.Lhs) != 1 || len(n.Rhs) != 1 || replacement != counterpart(n.Tok) ||
		!hasNumberType(e.pkg.TypesInfo.TypeOf(n.Lhs[0])) || e.neutralOperand(n.Tok, n.Lhs[0], n.Rhs[0]) {
		return false
	}
	loop, ok := ancestors[len(ancestors)-1].(*ast.ForStmt)
	return !ok || loop.Post != ast.Stmt(n)
}

// guard removes the statement with which a branch leaves early.
func (e *sourceEdits) guard(n *ast.IfStmt, ancestors []ast.Node) {
	if e.rawSource || n.Else != nil || len(n.Body.List) == 0 {
		return
	}
	last, rule := n.Body.List[len(n.Body.List)-1], "guard-outcome"
	switch exit := last.(type) {
	case *ast.ReturnStmt:
	case *ast.BranchStmt:
		if exit.Tok != token.BREAK && exit.Tok != token.CONTINUE ||
			exit.Label != nil && labelUses(exit.Label.Name, ancestors) < 2 {
			return // Go rejects a label that nothing uses.
		}
	case *ast.ExprStmt:
		call, ok := exit.X.(*ast.CallExpr)
		if !ok {
			return
		}
		if id, ok := ast.Unparen(call.Fun).(*ast.Ident); !ok || !e.builtin(id, "panic") {
			return
		}
		rule = "statement-remove" // which already had this edit, with this ID
	default:
		return
	}
	if leavesAnyway(last, n, ancestors) || leavesEndlessLoop(last, ancestors) {
		return
	}
	if edit := e.replace(last, rule, ""); edit != nil {
		start, end := e.positions.Offset(last.Pos()), e.positions.Offset(last.End())
		e.wrap(edit, Span{start, end}, Span{start, end}, "if "+probeName+"Keep("+probeSite+") { ", " }", ancestors)
	}
}

func labelUses(name string, ancestors []ast.Node) int {
	uses := 0
	ast.Inspect(enclosingFunction(ancestors), func(node ast.Node) bool {
		if branch, ok := node.(*ast.BranchStmt); ok && branch.Label != nil && branch.Label.Name == name {
			uses++
		}
		return true
	})
	return uses
}

// leavesAnyway reports whether control goes to the same place without the exit
// at the end of the branch, because nothing follows it there.
func leavesAnyway(exit ast.Stmt, branch *ast.IfStmt, ancestors []ast.Node) bool {
	returned, isReturn := exit.(*ast.ReturnStmt)
	jump, isJump := exit.(*ast.BranchStmt)
	if !isReturn && !isJump || isReturn && len(returned.Results) != 0 || isJump && jump.Label != nil {
		return false
	}
	current := ast.Node(branch)
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch parent := ancestors[i].(type) {
		case *ast.BlockStmt:
			if parent.List[len(parent.List)-1] != current {
				return false
			}
		case *ast.CaseClause:
			if parent.Body[len(parent.Body)-1] != current {
				return false
			}
			if isJump && jump.Tok == token.BREAK {
				return true
			}
			i-- // the block that holds the clauses
		case *ast.CommClause:
			if len(parent.Body) == 0 || parent.Body[len(parent.Body)-1] != current {
				return false
			}
			if isJump && jump.Tok == token.BREAK {
				return true
			}
			i--
		case *ast.IfStmt, *ast.LabeledStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
		case *ast.ForStmt, *ast.RangeStmt:
			return isJump && jump.Tok == token.CONTINUE
		case *ast.FuncDecl, *ast.FuncLit:
			return isReturn
		default:
			return false
		}
		current = ancestors[i]
	}
	return false
}

// leavesEndlessLoop reports whether exit is a way out of a loop without a
// condition. Without it the loop mostly runs until the time limit.
func leavesEndlessLoop(exit ast.Stmt, ancestors []ast.Node) bool {
	if jump, ok := exit.(*ast.BranchStmt); ok && jump.Tok == token.CONTINUE {
		return false
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch parent := ancestors[i].(type) {
		case *ast.ForStmt:
			return parent.Cond == nil
		case *ast.RangeStmt, *ast.FuncLit, *ast.FuncDecl:
			return false
		}
	}
	return false
}

// targetsReturn selects the returned values that can be missing: pointers,
// errors, and the true or false that says whether there is a value.
func (e *sourceEdits) targetsReturn(expr ast.Expr, typ types.Type) bool {
	if typ == nil {
		return false
	}
	// Where nil is no value of the type, or has another meaning, the edit would
	// be return-zero, which is not in the profile.
	if _, parameter := types.Unalias(typ).(*types.TypeParam); parameter {
		return false
	}
	switch u := typ.Underlying().(type) {
	case *types.Basic:
		id, ok := ast.Unparen(expr).(*ast.Ident)
		return ok && u.Info()&types.IsBoolean != 0 && (e.builtin(id, "true") || e.builtin(id, "false"))
	case *types.Pointer:
		return e.nameAvailable(expr.Pos(), "nil")
	case *types.Interface:
		return e.nameAvailable(expr.Pos(), "nil") && types.Implements(typ, types.Universe.Lookup("error").Type().Underlying().(*types.Interface))
	}
	return false
}

// wrapReturn switches a returned value to nil with a second return statement in
// front of the original, because `return nil` does not evaluate the value.
// result is the declared type of the value.
func (e *sourceEdits) wrapReturn(edit *Edit, n *ast.ReturnStmt, index int, result types.Type, ancestors []ast.Node) {
	values := make([]string, len(n.Results))
	for i, result := range n.Results {
		values[i] = e.text(result)
	}
	differs := "0 == 0"
	switch value := ast.Unparen(n.Results[index]).(type) {
	case *ast.Ident, *ast.SelectorExpr:
		typ := e.pkg.TypesInfo.TypeOf(value)
		// An interface that holds a nil pointer is not nil itself.
		boxes := types.IsInterface(result) && !types.IsInterface(typ)
		if noPanicExpr(value, e.pkg.TypesInfo) && canBeNil(typ) && !boxes && e.readsEarly(value, n, ancestors) {
			differs = values[index] + " != nil"
		}
	}
	values[index] = "nil"
	start, end := e.positions.Offset(n.Pos()), e.positions.Offset(n.End())
	e.wrap(edit, Span{start, end}, Span{start, end},
		"if "+probeName+"Switch("+probeSite+", "+differs+") { return "+strings.Join(values, ", ")+" }; ", "", ancestors)
}

// readsEarly reports whether value is the same before the return statement n as
// when n returns it. The calls in the other results can change a variable first.
func (e *sourceEdits) readsEarly(value ast.Expr, n *ast.ReturnStmt, ancestors []ast.Node) bool {
	order := e.evalOrder(ancestors)
	return order != nil && (!order.callAfter(n, n.Pos()) || order.stable(value))
}

// canBeNil is false for an error whose type is, say, a string.
func canBeNil(typ types.Type) bool {
	if _, isParam := typ.(*types.TypeParam); typ == nil || isParam {
		return false
	}
	switch u := typ.Underlying().(type) {
	case *types.Interface, *types.Pointer, *types.Map, *types.Slice, *types.Chan, *types.Signature:
		return true
	case *types.Basic:
		return u.Kind() == types.UntypedNil || u.Kind() == types.UnsafePointer
	}
	return false
}

// repeatable reports whether evaluating expr twice is the same as once.
func repeatable(expr ast.Expr) bool {
	switch e := expr.(type) {
	case nil:
		return true
	case *ast.Ident, *ast.BasicLit:
		return true
	case *ast.ParenExpr:
		return repeatable(e.X)
	case *ast.SelectorExpr:
		return repeatable(e.X)
	case *ast.StarExpr:
		return repeatable(e.X)
	case *ast.IndexExpr:
		return repeatable(e.X) && repeatable(e.Index)
	case *ast.BinaryExpr:
		return repeatable(e.X) && repeatable(e.Y)
	}
	return false
}

// hasProbedPart reports whether an edit inside of expr, which is repeatable, can
// have a probe. The bytes that wrap adds would then evaluate the original part
// again while the probe has switched on the mutant, and that can panic.
func (e *sourceEdits) hasProbedPart(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.BinaryExpr:
			found = true
		case *ast.IndexExpr:
			found = found || e.isSequence(n.X) && e.isNumericConstant(n.Index, 0)
		}
		return !found
	})
	return found
}

// isSequence reports whether the elements of expr have an order that its length
// can change: a slice or a string. The elements of an array often have roles.
func (e *sourceEdits) isSequence(expr ast.Expr) bool {
	tv := e.pkg.TypesInfo.Types[expr]
	if tv.Type == nil || tv.IsType() || tv.Value != nil {
		return false
	}
	switch t := tv.Type.Underlying().(type) {
	case *types.Slice:
		return true
	case *types.Basic:
		return t.Info()&types.IsString != 0
	}
	return false
}

// lastIndexOf reports whether expr is len(xs)-1 for the source text xs.
func (e *sourceEdits) lastIndexOf(expr ast.Expr, xs string) bool {
	difference, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok || difference.Op != token.SUB || !e.isNumericConstant(difference.Y, 1) {
		return false
	}
	call, ok := ast.Unparen(difference.X).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || e.text(call.Args[0]) != xs {
		return false
	}
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	return ok && e.builtin(id, "len")
}

// sequenceIndex exchanges xs[0] and xs[len(xs)-1].
func (e *sourceEdits) sequenceIndex(n *ast.IndexExpr, ancestors []ast.Node) {
	if e.rawSource || !e.isSequence(n.X) || !repeatable(n.X) || !e.nameAvailable(n.Pos(), "len") {
		return
	}
	xs := e.text(n.X)
	var replacement string
	switch {
	case e.lastIndexOf(n.Index, xs):
		replacement = xs + "[0]"
	case e.isNumericConstant(n.Index, 0):
		if _, literal := ast.Unparen(n.Index).(*ast.BasicLit); !literal {
			return
		}
		replacement = xs + "[len(" + xs + ")-1]"
	default:
		return
	}
	edit := e.replace(n, "sequence-end", replacement)
	if edit == nil || e.hasProbedPart(n.X) || !e.orderAllows(n, ancestors) {
		return
	}
	index := Span{e.positions.Offset(n.Index.Pos()), e.positions.Offset(n.Index.End())}
	e.wrap(edit, index, index, probeName+"End("+probeSite+", ", ", len("+xs+"))", ancestors)
}

// sequenceSlice exchanges xs[1:] and xs[:len(xs)-1].
func (e *sourceEdits) sequenceSlice(n *ast.SliceExpr, ancestors []ast.Node) {
	if e.rawSource || n.Slice3 || !e.isSequence(n.X) || !repeatable(n.X) || !e.nameAvailable(n.Pos(), "len") {
		return
	}
	xs := e.text(n.X)
	length := "len(" + xs + ")"
	open, end := e.positions.Offset(n.Lbrack)+1, e.positions.Offset(n.Rbrack)
	switch {
	case n.High == nil && n.Low != nil && e.isNumericConstant(n.Low, 1):
		edit := e.replace(n, "sequence-end", xs+"[:"+length+"-1]")
		if edit != nil && !e.hasProbedPart(n.X) && e.orderAllows(n, ancestors) {
			low := Span{e.positions.Offset(n.Low.Pos()), e.positions.Offset(n.Low.End())}
			before, after := probeName+"Low("+probeSite+", ", ""
			if !types.Identical(e.pkg.TypesInfo.TypeOf(n.Low), types.Typ[types.Int]) {
				before, after = before+probeName+"Int(", ")"
			}
			e.wrap(edit, Span{open, end}, low, before,
				after+", "+length+"):"+probeName+"High("+probeSite+", "+length+", "+length+")", ancestors)
		}
	case n.Low == nil && n.High != nil && e.lastIndexOf(n.High, xs):
		edit := e.replace(n, "sequence-end", xs+"[1:]")
		if edit != nil && !e.hasProbedPart(n.X) && e.orderAllows(n, ancestors) {
			high := Span{e.positions.Offset(n.High.Pos()), e.positions.Offset(n.High.End())}
			e.wrap(edit, Span{open, end}, high, probeName+"Low("+probeSite+", 0, "+length+"):"+probeName+"High("+probeSite+", ",
				", "+length+")", ancestors)
		}
	}
}

// renamed returns the text of the called function with another name.
func (e *sourceEdits) renamed(call *ast.CallExpr, callee semanticCallee, name string) string {
	start := e.positions.Offset(call.Fun.Pos())
	fun := e.text(call.Fun)
	at := e.positions.Offset(callee.name.Pos()) - start
	return fun[:at] + name + fun[at+len(callee.name.Name):]
}

// wrapExtreme switches a call of a minimum to the maximum or the other way.
func (e *sourceEdits) wrapExtreme(edit *Edit, call *ast.CallExpr, callee semanticCallee, other string, ancestors []ast.Node) {
	if edit == nil || call.Ellipsis.IsValid() {
		return
	}
	for _, arg := range call.Args {
		if hasContextualShift(arg, e.pkg.TypesInfo) {
			return
		}
	}
	functions := e.text(call.Fun) + ", " + e.renamed(call, callee, other) + ", "
	modern := e.supports("go1.21")
	var before string
	switch name := callee.name.Name; {
	case callee.function == nil:
		if !modern || e.packageDeclares("min", "max", "string") || !e.orderAllows(call, ancestors) {
			return
		}
		smallest := "0 != 0"
		if name == "min" {
			smallest = "0 == 0"
		}
		before = "Extreme(" + probeSite + ", " + smallest + ", "
	case callee.function.Pkg().Path() == "math":
		if len(call.Args) != 2 {
			return
		}
		before = "Pair(" + probeSite + ", " + functions
	case name == "Min" || name == "Max":
		if !modern || len(call.Args) != 1 || e.packageDeclares("string") {
			return
		}
		before = "Slice(" + probeSite + ", " + functions
	default:
		if !modern || len(call.Args) != 2 {
			return
		}
		before = "SliceFunc(" + probeSite + ", " + functions
	}
	span := Span{e.positions.Offset(call.Pos()), e.positions.Offset(call.End())}
	args := Span{e.positions.Offset(call.Lparen) + 1, e.positions.Offset(call.Rparen)}
	e.wrap(edit, span, args, probeName+before, ")", ancestors)
}

// sortOrder makes a sort go the other way.
func (e *sourceEdits) sortOrder(call *ast.CallExpr, callee semanticCallee, ancestors []ast.Node) {
	const rule = "sort-order"
	name, inSlices := callee.name.Name, callee.function.Pkg().Path() == "slices"
	if len(call.Args) == 0 || call.Ellipsis.IsValid() {
		return
	}
	first := call.Args[0]
	switch {
	case !inSlices && (name == "Sort" || name == "Stable"):
		if !e.canNameAlternative(callee, "Reverse") {
			return
		}
		reverse := e.renamed(call, callee, "Reverse")
		replacement := reverse + "(" + e.text(first) + ")"
		if inner, ok := ast.Unparen(first).(*ast.CallExpr); ok && e.isReverse(inner) {
			replacement = e.text(inner.Args[0])
		}
		if edit := e.replace(first, rule, replacement); edit != nil {
			span := Span{e.positions.Offset(first.Pos()), e.positions.Offset(first.End())}
			e.wrap(edit, span, span, probeName+"Sorted("+probeSite+", "+reverse+")(", ")", ancestors)
		}
	case len(call.Args) == 2 && (!inSlices || name != "Sort"):
		compare, probe := call.Args[1], "Less("
		if inSlices {
			probe = "Reversed("
		}
		var edit *Edit
		if literal, ok := ast.Unparen(compare).(*ast.FuncLit); ok {
			edit = e.swapParameters(literal, rule)
		} else if !inSlices && e.nameAvailable(call.Pos(), "int") && e.nameAvailable(call.Pos(), "bool") {
			// Like the original, evaluate the expression once and at the call. It
			// stays outside the scope of the new names, so they cannot hide its own.
			edit = e.replace(compare, rule, "func(tmtLess func(int, int) bool) func(int, int) bool { return func(tmtI, tmtJ int) bool { return tmtLess(tmtJ, tmtI) } }("+e.text(compare)+")")
		} else if inSlices {
			e.reverseAfter(call, callee, ancestors)
			return
		}
		if edit != nil {
			span := Span{e.positions.Offset(compare.Pos()), e.positions.Offset(compare.End())}
			e.wrap(edit, span, span, probeName+probe+probeSite+", ", ")", ancestors)
		}
	case inSlices && name == "Sort" && len(call.Args) == 1:
		e.reverseAfter(call, callee, ancestors)
	case !inSlices && len(call.Args) == 1:
		wrapper := map[string]string{"Ints": "IntSlice", "Strings": "StringSlice", "Float64s": "Float64Slice"}[name]
		if wrapper == "" || !callee.qualified || isNilIdent(first, e.pkg.TypesInfo) {
			return // nil has no order
		}
		replacement := e.renamed(call, callee, "Sort") + "(" + e.renamed(call, callee, "Reverse") + "(" +
			e.renamed(call, callee, wrapper) + "(" + e.text(first) + ")))"
		edit := e.replace(call, rule, replacement)
		if name != "Float64s" {
			e.wrapReverse(edit, call, ancestors)
		} else if edit != nil && e.isListedStatement(ancestors) {
			// Equal floats can differ: 0 and -0, or two NaNs. Reversing the result
			// would exchange them, but the replacement does not.
			span := Span{e.positions.Offset(call.Pos()), e.positions.Offset(call.End())}
			e.wrap(edit, span, span, "if "+probeName+"Switch("+probeSite+", 0 == 0) { "+replacement+" } else { ", " }", ancestors)
		}
	}
}

func (e *sourceEdits) isReverse(call *ast.CallExpr) bool {
	selector, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	function, ok := e.pkg.TypesInfo.Uses[selector.Sel].(*types.Func)
	return ok && function.FullName() == "sort.Reverse"
}

// swapParameters exchanges the names of the two parameters of a comparison.
func (e *sourceEdits) swapParameters(literal *ast.FuncLit, rule string) *Edit {
	var names []*ast.Ident
	for _, field := range literal.Type.Params.List {
		names = append(names, field.Names...)
	}
	if len(names) != 2 || names[0].Name == "_" || names[1].Name == "_" {
		return nil
	}
	between := e.file.Data[e.positions.Offset(names[0].End()):e.positions.Offset(names[1].Pos())]
	return e.add(names[0].Pos(), names[1].End(), names[0].Pos(), rule, names[1].Name+string(between)+names[0].Name)
}

// reverseAfter adds a call of slices.Reverse behind a sort statement.
func (e *sourceEdits) reverseAfter(call *ast.CallExpr, callee semanticCallee, ancestors []ast.Node) {
	// A list of statements has to hold the sort for a second one to follow it.
	if !e.isListedStatement(ancestors) || !repeatable(call.Args[0]) || !e.canNameAlternative(callee, "Reverse") {
		return
	}
	function := ast.Expr(call.Fun)
	if _, plain := ast.Unparen(function).(*ast.SelectorExpr); !plain {
		if _, plain = ast.Unparen(function).(*ast.Ident); !plain {
			return // the type arguments of the sort do not fit Reverse
		}
	}
	xs := e.text(call.Args[0])
	edit := e.replace(call, "sort-order", e.text(call)+"; "+e.renamed(call, callee, "Reverse")+"("+xs+")")
	e.wrapReverse(edit, call, ancestors)
}

func (e *sourceEdits) isListedStatement(ancestors []ast.Node) bool {
	if len(ancestors) < 2 {
		return false
	}
	statement, ok := ancestors[len(ancestors)-1].(*ast.ExprStmt)
	if !ok {
		return false
	}
	switch parent := ancestors[len(ancestors)-2].(type) {
	case *ast.BlockStmt, *ast.CaseClause:
		return true
	case *ast.CommClause:
		return parent.Comm != ast.Stmt(statement)
	}
	return false
}

func (e *sourceEdits) wrapReverse(edit *Edit, call *ast.CallExpr, ancestors []ast.Node) {
	if edit == nil || !e.isListedStatement(ancestors) || !repeatable(call.Args[0]) {
		return
	}
	span := Span{e.positions.Offset(call.Pos()), e.positions.Offset(call.End())}
	xs := e.text(call.Args[0])
	after := "; " + probeName + "Reverse(" + probeSite + ", " + xs + ")"
	if !noPanicExpr(call.Args[0], e.pkg.TypesInfo) {
		// The sort, comparison, or another mutant can change what xs reads, so that a
		// second evaluation panics. Only this mutant may do that.
		after = "; if " + probeName + "Switch(" + probeSite + ", 0 == 0) { " + probeName + "Flip(" + xs + ") }"
	}
	e.wrap(edit, span, span, "", after, ancestors)
}

// wrap lets a probe switch edit on: the bytes of span become before, the
// instrumented bytes of inner, and after. The edit keeps no site, and is
// replayed from its source, where that is impossible.
func (e *sourceEdits) wrap(edit *Edit, span, inner Span, before, after string, ancestors []ast.Node) {
	if !e.probes || e.rawSource || len(ancestors) < 2 {
		return
	}
	fn, ok := ancestors[1].(*ast.FuncDecl)
	if !ok || hasCompilerDirective(fn) || slices.ContainsFunc(ancestors, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		return ok && e.discardsOperand(call)
	}) {
		return
	}
	// The instrumented file keeps the line of every statement.
	if strings.Contains(before+after, "\n") ||
		bytes.IndexByte(e.file.Data[span.Start:inner.Start], '\n') >= 0 || bytes.IndexByte(e.file.Data[inner.End:span.End], '\n') >= 0 {
		return
	}
	site := &Site{
		File: edit.File, Line: edit.Line, Column: edit.Column, StartLine: edit.StartLine, EndLine: edit.EndLine,
		Start: span.Start, End: span.End, OperatorAt: span.Start, LeftStart: inner.Start, LeftEnd: inner.End,
		Expression: edit.Before, Wrap: true, WrapBefore: before, WrapAfter: after,
	}
	e.file.Sites = append(e.file.Sites, site)
	edit.Site, edit.ArithOp = site, 1
}

// evalOrder returns the evaluation order of the enclosing function declaration,
// or nil outside of one.
func (e *sourceEdits) evalOrder(ancestors []ast.Node) *evalOrder {
	if len(ancestors) < 2 {
		return nil
	}
	fn, ok := ancestors[1].(*ast.FuncDecl)
	if !ok {
		return nil
	}
	if e.order == nil || e.order.fn != fn {
		e.order = &evalOrder{fn: fn, info: e.pkg.TypesInfo}
	}
	return e.order
}

func (e *sourceEdits) orderAllows(expr ast.Expr, ancestors []ast.Node) bool {
	order := e.evalOrder(ancestors)
	if order == nil {
		return false
	}
	return order.allows(expr, ancestors) || safeStatement(ancestors, e.pkg.TypesInfo, make(map[ast.Stmt]bool))
}

// supports reports whether the module's language version is at least lang.
func (e *sourceEdits) supports(lang string) bool {
	if e.pkg.Module == nil || e.pkg.Module.GoVersion == "" {
		return true
	}
	return version.Compare(version.Lang("go"+e.pkg.Module.GoVersion), lang) >= 0
}

func (e *sourceEdits) packageDeclares(names ...string) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		return e.testDecls[name] || e.pkg.Types.Scope().Lookup(name) != nil
	})
}
