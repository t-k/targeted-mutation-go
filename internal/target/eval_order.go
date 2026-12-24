package target

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
)

// evalOrder decides whether a probe call may stand in for an expression of one
// function. Go fixes the order of calls, but not when a plain operand is read:
// the compiler reads x.y of `x.y + 1` after a later call in the same statement,
// while a probe call would read it before.
type evalOrder struct {
	fn       *ast.FuncDecl
	info     *types.Info
	unstable map[*types.Var]bool
}

// allows reports whether evaluating expr at its own position, instead of
// possibly later in the statement, is unobservable.
func (o *evalOrder) allows(expr ast.Expr, ancestors []ast.Node) bool {
	root, ok := evaluationRoot(expr, ancestors)
	if !ok {
		return false
	}
	return !o.callAfter(root, expr.End()) || o.stable(expr)
}

// evaluationRoot returns the largest enclosing node that is evaluated as one
// unit. The operands of && and || are units of their own: they are complete
// before anything after the operator starts.
func evaluationRoot(expr ast.Expr, ancestors []ast.Node) (ast.Node, bool) {
	child := ast.Node(expr)
	for i := len(ancestors) - 1; i >= 0; i-- {
		switch a := ancestors[i].(type) {
		case *ast.BinaryExpr:
			if a.Op == token.LAND || a.Op == token.LOR {
				return child, !inCommClause(ancestors[:i]) && !inRangeOperand(ancestors[:i])
			}
		case *ast.IfStmt, *ast.ForStmt, *ast.SwitchStmt, *ast.CaseClause:
			return child, true
		case *ast.AssignStmt, *ast.ReturnStmt, *ast.DeclStmt, *ast.IncDecStmt,
			*ast.ExprStmt, *ast.SendStmt, *ast.GoStmt, *ast.DeferStmt:
			return a, !inCommClause(ancestors[:i+1])
		case ast.Stmt:
			return nil, false
		}
		child = ancestors[i]
	}
	return nil, false
}

// inCommClause reports whether the innermost statement of ancestors is the
// communication of a select case. Those of all cases are evaluated together.
func inCommClause(ancestors []ast.Node) bool {
	for i := len(ancestors) - 1; i >= 0; i-- {
		if _, ok := ancestors[i].(ast.Stmt); !ok {
			continue
		}
		if i == 0 {
			return false
		}
		clause, ok := ancestors[i-1].(*ast.CommClause)
		return ok && clause.Comm == ancestors[i]
	}
	return false
}

// inRangeOperand reports whether ancestors end inside the operand of a range
// statement. Go does not evaluate an array there if only its length matters and
// it has no call in it, so a probe call would change that.
func inRangeOperand(ancestors []ast.Node) bool {
	for i := len(ancestors) - 1; i >= 0; i-- {
		if stmt, ok := ancestors[i].(ast.Stmt); ok {
			_, ranges := stmt.(*ast.RangeStmt)
			return ranges
		}
	}
	return false
}

func (o *evalOrder) callAfter(root ast.Node, end token.Pos) bool {
	found := false
	ast.Inspect(root, func(node ast.Node) bool {
		if found || node == nil {
			return false
		}
		switch n := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			found = n.Pos() >= end && o.info.Types[n].Value == nil && !o.info.Types[n.Fun].IsType() && !isLenOrCap(n, o.info)
		case *ast.UnaryExpr:
			found = n.Op == token.ARROW && n.Pos() >= end
		}
		return !found
	})
	return found
}

// stable reports whether no call can change the value of expr or whether it
// panics. Calls inside expr do not matter, because a probe does not move them.
func (o *evalOrder) stable(expr ast.Expr) bool {
	if o.info.Types[expr].Value != nil {
		return true
	}
	switch e := expr.(type) {
	case *ast.BasicLit, *ast.FuncLit:
		return true
	case *ast.ParenExpr:
		return o.stable(e.X)
	case *ast.Ident:
		if isNilIdent(e, o.info) {
			return true
		}
		v, ok := o.info.Uses[e].(*types.Var)
		return ok && o.stableVariable(v)
	case *ast.SelectorExpr:
		sel := o.info.Selections[e]
		return sel != nil && sel.Kind() == types.FieldVal && !sel.Indirect() && o.stable(e.X)
	case *ast.UnaryExpr:
		return e.Op == token.ARROW || e.Op != token.AND && o.stable(e.X)
	case *ast.BinaryExpr:
		switch e.Op {
		case token.QUO, token.REM:
			value := o.info.Types[e.Y].Value
			if value == nil || constant.Sign(value) == 0 {
				return false
			}
		case token.SHL, token.SHR:
			return false
		case token.EQL, token.NEQ:
			if !isNilIdent(e.X, o.info) && !isNilIdent(e.Y, o.info) &&
				!(noPanicComparableType(o.info.TypeOf(e.X)) && noPanicComparableType(o.info.TypeOf(e.Y))) {
				return false
			}
		}
		return o.stable(e.X) && o.stable(e.Y)
	case *ast.CallExpr:
		if o.info.Types[e.Fun].IsType() {
			return len(e.Args) == 1 && o.stable(e.Args[0]) && !convertsToArray(o.info.TypeOf(e.Fun))
		}
		if isLenOrCap(e, o.info) {
			switch o.info.TypeOf(e.Args[0]).Underlying().(type) {
			case *types.Slice, *types.Basic, *types.Array:
				return o.stable(e.Args[0])
			}
			return false
		}
		return true
	}
	return false
}

func convertsToArray(typ types.Type) bool {
	if pointer, ok := typ.Underlying().(*types.Pointer); ok {
		typ = pointer.Elem()
	}
	_, array := typ.Underlying().(*types.Array)
	return array
}

// stableVariable reports whether v is a local that only this function's own
// statements can change.
func (o *evalOrder) stableVariable(v *types.Var) bool {
	if o.unstable == nil {
		o.unstable = o.findUnstable()
	}
	return !v.IsField() && v.Pos() >= o.fn.Pos() && v.Pos() < o.fn.End() && !o.unstable[v]
}

func (o *evalOrder) findUnstable() map[*types.Var]bool {
	unstable := make(map[*types.Var]bool)
	mark := func(expr ast.Expr) {
		if v := rootVariable(expr, o.info); v != nil {
			unstable[v] = true
		}
	}
	ast.PreorderStack(o.fn, nil, func(node ast.Node, stack []ast.Node) bool {
		switch n := node.(type) {
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				mark(n.X)
			}
		case *ast.SliceExpr:
			// Slicing an array makes its elements reachable from elsewhere.
			if _, array := o.info.TypeOf(n.X).Underlying().(*types.Array); array {
				mark(n.X)
			}
		case *ast.SelectorExpr:
			// Calling a pointer method takes the address of its receiver.
			if sel := o.info.Selections[n]; sel != nil && sel.Kind() != types.FieldVal {
				mark(n.X)
			}
		case *ast.Ident:
			// A variable that a closure shares can change in any call.
			v, ok := o.info.Uses[n].(*types.Var)
			if !ok {
				return true
			}
			for i := len(stack) - 1; i >= 0; i-- {
				if literal, ok := stack[i].(*ast.FuncLit); ok && (v.Pos() < literal.Pos() || v.Pos() >= literal.End()) {
					unstable[v] = true
					break
				}
			}
		}
		return true
	})
	return unstable
}

// rootVariable returns the variable that holds the storage expr names, or nil
// when a pointer, slice or map leads to it.
func rootVariable(expr ast.Expr, info *types.Info) *types.Var {
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.SelectorExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.Ident:
			v, _ := info.Uses[e].(*types.Var)
			return v
		default:
			return nil
		}
	}
}

// fixedAddress reports whether no call can change which variable expr names.
func (o *evalOrder) fixedAddress(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return o.fixedAddress(e.X)
	case *ast.Ident:
		_, ok := o.info.Uses[e].(*types.Var)
		return ok
	case *ast.SelectorExpr:
		sel := o.info.Selections[e]
		if sel == nil {
			return true // a variable of another package
		}
		if sel.Kind() != types.FieldVal || len(sel.Index()) != 1 {
			return false
		}
		if _, pointer := sel.Recv().Underlying().(*types.Pointer); pointer {
			return o.stable(e.X)
		}
		return o.fixedAddress(e.X)
	}
	return false
}
