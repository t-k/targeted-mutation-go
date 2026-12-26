package target

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"golang.org/x/tools/go/packages"
)

var binaryFamilies = [][]token.Token{
	{token.LSS, token.LEQ, token.GTR, token.GEQ, token.EQL, token.NEQ},
	{token.ADD, token.SUB, token.MUL, token.QUO, token.REM},
	{token.AND, token.OR, token.XOR, token.AND_NOT},
	{token.SHL, token.SHR},
	{token.LAND, token.LOR},
}

var compoundFamilies = [][]token.Token{
	{token.ADD_ASSIGN, token.SUB_ASSIGN, token.MUL_ASSIGN, token.QUO_ASSIGN, token.REM_ASSIGN},
	{token.AND_ASSIGN, token.OR_ASSIGN, token.XOR_ASSIGN, token.AND_NOT_ASSIGN},
	{token.SHL_ASSIGN, token.SHR_ASSIGN},
}

type editKey struct {
	start, end  int
	replacement string
}

type sourceEdits struct {
	file      *File
	positions *token.File
	pkg       *packages.Package
	scope     Scope
	probed    map[int]*Site
	pivots    map[int]*Site
	added     map[editKey]bool
	rawSource bool
	// targeted limits the rules to the default profile.
	targeted bool
	// probes allows new sites for edits that wrap needs.
	probes    bool
	testDecls map[string]bool
	order     *evalOrder
}

func discoverSourceEdits(file *File, tree *ast.File, positions *token.File, pkg *packages.Package, scope Scope, rawSource, probes, checkBodies bool, testDecls map[string]bool) {
	edits := newSourceEdits(file, positions, pkg, scope, rawSource, probes, testDecls)
	ast.PreorderStack(tree, nil, edits.visit)
	if checkBodies {
		edits.checkBodies(tree)
	}
}

func newSourceEdits(file *File, positions *token.File, pkg *packages.Package, scope Scope, rawSource, probes bool, testDecls map[string]bool) *sourceEdits {
	edits := &sourceEdits{file: file, positions: positions, pkg: pkg, scope: scope,
		probed: make(map[int]*Site, len(file.Sites)), pivots: make(map[int]*Site), added: make(map[editKey]bool),
		rawSource: rawSource, probes: probes, testDecls: testDecls}
	for _, site := range file.Sites {
		edits.probed[site.OperatorAt] = site
		if site.LiteralAt != 0 {
			edits.pivots[site.LiteralAt] = site
		}
	}
	return edits
}

func (e *sourceEdits) visit(node ast.Node, ancestors []ast.Node) bool {
	if !e.inScope(node.Pos(), node.End()) {
		return false
	}
	var parent ast.Node
	if len(ancestors) != 0 {
		parent = ancestors[len(ancestors)-1]
	}
	switch n := node.(type) {
	case *ast.ImportSpec:
		return false
	case *ast.BinaryExpr:
		e.binary(n, ancestors)
		e.integerRounding(n)
	case *ast.UnaryExpr:
		e.unary(n)
	case *ast.BasicLit:
		if field, ok := parent.(*ast.Field); ok && field.Tag == n {
			return false
		}
		e.literal(n, ancestors)
	case *ast.Ident:
		switch {
		case e.builtin(n, "true"):
			e.boolean(n, false, "boolean-literal")
		case e.builtin(n, "false"):
			e.boolean(n, true, "boolean-literal")
		}
	case *ast.AssignStmt:
		e.assign(n, ancestors)
	case *ast.IncDecStmt:
		if edit := e.swap(n.TokPos, n.Tok, token.DEC, token.INC); edit != nil {
			edit.Category = categoryArithmetic
			if site := e.probed[e.positions.Offset(n.TokPos)]; site != nil && site.Assign && site.IncDec {
				edit.Site = site
				if n.Tok == token.INC {
					edit.ArithOp = 2
				} else {
					edit.ArithOp = 1
				}
			}
		}
		e.replace(n, "statement-remove", "_ = "+e.text(n.X))
		e.remove(n, parent)
	case *ast.ExprStmt, *ast.DeferStmt, *ast.GoStmt, *ast.SendStmt:
		e.remove(n, parent)
	case *ast.BranchStmt:
		e.swap(n.TokPos, n.Tok, token.CONTINUE, token.BREAK)
	case *ast.IfStmt:
		e.condition(n.Cond)
		e.guard(n, ancestors)
	case *ast.IndexExpr:
		e.sequenceIndex(n, ancestors)
	case *ast.SliceExpr:
		e.sequenceSlice(n, ancestors)
	case *ast.ForStmt:
		e.condition(n.Cond)
	case *ast.RangeStmt:
		firstBreak := false
		if len(n.Body.List) > 0 {
			if branch, ok := n.Body.List[0].(*ast.BranchStmt); ok {
				firstBreak = branch.Tok == token.BREAK && branch.Label == nil
			}
		}
		if !firstBreak {
			e.add(n.Body.Lbrace+1, n.Body.Lbrace+1, n.Body.Lbrace, "range-break", " break;")
		}
	case *ast.BlockStmt:
		if len(n.List) > 0 {
			if edit := e.add(n.Lbrace+1, n.Rbrace, n.Lbrace, "empty-block", ""); edit != nil && len(ancestors) > 0 && requiresTerminator(n, ancestors[len(ancestors)-1]) {
				edit.MissingReturn = true
			}
		}
	case *ast.CaseClause:
		e.caseBody(n.Colon, n.Body)
	case *ast.CommClause:
		e.caseBody(n.Colon, n.Body)
	case *ast.ReturnStmt:
		e.returns(n, ancestors)
	case *ast.CallExpr:
		e.errorf(n)
		e.semanticCall(n, ancestors)
	}
	return true
}

func (e *sourceEdits) inScope(start, end token.Pos) bool {
	if end > start {
		end--
	}
	return e.scope.Contains(e.file.Path, e.positions.PositionFor(start, false).Line, e.positions.PositionFor(end, false).Line)
}

func (e *sourceEdits) text(node ast.Node) string {
	return string(e.file.Data[e.positions.Offset(node.Pos()):e.positions.Offset(node.End())])
}

func requiresTerminator(block *ast.BlockStmt, parent ast.Node) bool {
	// A function with results must end in a terminating statement.
	switch fn := parent.(type) {
	case *ast.FuncDecl:
		return fn.Body == block && fn.Type.Results.NumFields() > 0
	case *ast.FuncLit:
		return fn.Body == block && fn.Type.Results.NumFields() > 0
	}
	return false
}

func (e *sourceEdits) add(start, end, anchor token.Pos, kind, replacement string) *Edit {
	if !e.inScope(start, end) {
		return nil
	}
	from, to := e.positions.Offset(start), e.positions.Offset(end)
	original := string(e.file.Data[from:to])
	key := editKey{from, to, replacement}
	if original == replacement || e.added[key] {
		return nil
	}
	e.added[key] = true
	pos := e.positions.PositionFor(anchor, false)
	startLine := e.positions.PositionFor(start, false).Line
	endPos := end
	if endPos > start {
		endPos--
	}
	endLine := e.positions.PositionFor(endPos, false).Line
	e.file.Edits = append(e.file.Edits, Edit{File: e.file.Path, Line: pos.Line, Column: pos.Column,
		StartLine: startLine, EndLine: endLine,
		Start: from, End: to, Before: original, After: replacement, Kind: kind})
	return &e.file.Edits[len(e.file.Edits)-1]
}

func (e *sourceEdits) replace(node ast.Node, kind, replacement string) *Edit {
	return e.add(node.Pos(), node.End(), node.Pos(), kind, replacement)
}

func (e *sourceEdits) operator(pos token.Pos, op, replacement token.Token) *Edit {
	return e.add(pos, pos+token.Pos(len(op.String())), pos, "source-operator", replacement.String())
}

func (e *sourceEdits) swap(pos token.Pos, original, first, second token.Token) *Edit {
	switch original {
	case first:
		return e.operator(pos, original, second)
	case second:
		return e.operator(pos, original, first)
	}
	return nil
}

func (e *sourceEdits) binary(n *ast.BinaryExpr, ancestors []ast.Node) {
	var parent ast.Node
	if len(ancestors) != 0 {
		parent = ancestors[len(ancestors)-1]
	}
	first := len(e.file.Edits)
	defer func() {
		for i := first; i < len(e.file.Edits); i++ {
			if edit := &e.file.Edits[i]; edit.Kind == "source-operator" || edit.Kind == "operator-grouping" {
				edit.Category = operatorCategory(n.Op)
			}
		}
	}()
	original := operator(n.Op)
	site := e.probed[e.positions.Offset(n.OpPos)]
	for _, family := range binaryFamilies {
		if !slices.Contains(family, n.Op) {
			continue
		}
		for _, replacement := range family {
			if n.Op == replacement || (n.Op == token.ADD || n.Op == token.SUB) && replacement == token.REM {
				continue
			}
			if e.targeted && !e.targetsOperator(n, replacement, site, ancestors) {
				continue
			}
			if e.isBoundEquivalent(n, replacement) {
				e.recordAutoSuppressed(n.OpPos, "source-operator", "", replacement.String(), "", "equivalent at type bound")
				continue
			}
			other := operator(replacement)
			grouped := changesGrouping(n, parent, replacement) || e.joinsToken(n.OpPos, n.Op, replacement)
			if site != nil && !grouped {
				if site.Arith {
					repCode := arithCode(replacement)
					if repCode != 0 {
						edited := *n
						edited.Op = replacement
						valid := e.check(n.Pos(), &edited)
						if !valid && (e.targeted || e.pkg.TypesInfo.Types[n].Value == nil) {
							continue
						}
						if edit := e.operator(n.OpPos, n.Op, replacement); edit != nil && valid {
							edit.Site, edit.ArithOp = site, repCode
						}
					}
					continue
				}
				if site.Shift {
					repCode := shiftCode(replacement)
					if repCode != 0 {
						edited := *n
						edited.Op = replacement
						if e.pkg.TypesInfo.Types[n].Value != nil || e.check(n.Pos(), &edited) {
							if edit := e.operator(n.OpPos, n.Op, replacement); edit != nil {
								edit.Site, edit.ArithOp = site, repCode
							}
						}
					}
					continue
				}
				if site.Logic {
					if edit := e.operator(n.OpPos, n.Op, replacement); edit != nil {
						edit.Site, edit.ArithOp = site, 1
					}
					continue
				}
				if site.Bool {
					if (n.Op == token.EQL && replacement == token.NEQ) || (n.Op == token.NEQ && replacement == token.EQL) {
						if edit := e.operator(n.OpPos, n.Op, replacement); edit != nil {
							edit.Site, edit.ArithOp = site, 1
						}
						continue
					}
					// The inverted result is that of the inverted operator, except for NaN.
					if other == original.Negate() && !hasFloatType(e.pkg.TypesInfo.TypeOf(n.X)) {
						if edit := e.operator(n.OpPos, n.Op, replacement); edit != nil {
							edit.Site, edit.ArithOp = site, 1
						}
						continue
					}
					// Fall through to type-check ordered replacements (e.g. generic T ~int)
					// that the boolean equality probe cannot represent.
				} else {
					if !site.String && (other == original.Boundary() || other == original.Negate()) {
						continue
					}
					// The already-typed operands admit all six comparison operators.
					if edit := e.operator(n.OpPos, n.Op, replacement); edit != nil {
						if site.Reversed {
							other = other.Reverse()
						}
						edit.Site, edit.Operator = site, other
					}
					continue
				}
			}
			edited := *n
			edited.Op = replacement
			// A standalone type check lacks the enclosing constant declaration's iota.
			valid := e.pkg.TypesInfo.Types[n].Value != nil || e.check(n.Pos(), &edited)
			switch {
			case valid && !grouped:
				e.operator(n.OpPos, n.Op, replacement)
			case grouped:
				// Some peers edit source tokens and others print an edited AST.
				if !e.targeted {
					e.operator(n.OpPos, n.Op, replacement)
				}
				if valid {
					if edit := e.replace(n, "operator-grouping", "(("+e.text(n.X)+") "+replacement.String()+" ("+e.text(n.Y)+"))"); edit != nil && site != nil {
						switch {
						case site.Arith:
							if repCode := arithCode(replacement); repCode != 0 {
								edit.Site, edit.ArithOp = site, repCode
							}
						case site.Shift:
							if repCode := shiftCode(replacement); repCode != 0 {
								edit.Site, edit.ArithOp = site, repCode
							}
						case site.Logic:
							edit.Site, edit.ArithOp = site, 1
						}
					}
				}
			}
		}
		break
	}
	if n.Op == token.LAND || n.Op == token.LOR {
		// add() は e.file.Edits の要素ポインタを返す。次の追加で配列が再確保されると古いポインタへの書き込みが失われるので、
		// 左オペランドの編集は右オペランドの編集を追加する前に仕上げる。
		logic := site != nil && site.Logic
		// A probe can drop the last use of a variable, which the source edit cannot
		// without a repair. The full catalogue leaves that to the compiler.
		// Dropping a whole chain a && b of (a && b) && c is no better than dropping a.
		if !e.targeted || !isChain(n.X, n.Op) {
			if leftEdit := e.boolean(n.X, n.Op == token.LAND, "boolean-operand"); logic && leftEdit != nil && (e.targeted || site.CanDropLeft) && e.separatesBoolean(leftEdit) {
				leftEdit.Site, leftEdit.ArithOp = site, 2
			}
		}
		if e.targeted && isChain(n.Y, n.Op) {
			return
		}
		if rightEdit := e.boolean(n.Y, n.Op == token.LAND, "boolean-operand"); logic && rightEdit != nil && (e.targeted || site.CanDropRight) && e.separatesBoolean(rightEdit) {
			rightEdit.Site, rightEdit.ArithOp = site, 3
		}
	}
	if !e.targeted && n.Op == token.NEQ && (e.errorAndNil(n.X, n.Y) || e.errorAndNil(n.Y, n.X)) {
		e.boolean(n, false, "error-check")
	}
}

func isChain(expr ast.Expr, op token.Token) bool {
	operand, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	return ok && operand.Op == op
}

func (e *sourceEdits) recordAutoSuppressed(pos token.Pos, rule, category, mutation, pkgQualifier, reason string) {
	if !pos.IsValid() || e.positions == nil {
		return
	}
	p := e.positions.PositionFor(pos, false)
	e.file.AutoSuppressed = append(e.file.AutoSuppressed, AutoSuppressedEdit{
		File:         e.file.Path,
		Line:         p.Line,
		Column:       p.Column,
		Rule:         rule,
		Category:     category,
		Mutation:     mutation,
		PkgQualifier: pkgQualifier,
		Reason:       reason,
	})
}

func (e *sourceEdits) isBoundEquivalent(n *ast.BinaryExpr, replacement token.Token) bool {
	if e.rawSource || e.pkg == nil || e.pkg.TypesInfo == nil {
		return false
	}
	if e.exprAtMinBound(n.X, n.Y) {
		return boundPair(n.Op, replacement, token.EQL, token.LEQ) ||
			boundPair(n.Op, replacement, token.NEQ, token.GTR)
	}
	if e.exprAtMinBound(n.Y, n.X) {
		return boundPair(n.Op, replacement, token.EQL, token.GEQ) ||
			boundPair(n.Op, replacement, token.NEQ, token.LSS)
	}
	if e.exprAtMaxBound(n.X, n.Y) {
		return boundPair(n.Op, replacement, token.EQL, token.GEQ) ||
			boundPair(n.Op, replacement, token.NEQ, token.LSS)
	}
	if e.exprAtMaxBound(n.Y, n.X) {
		return boundPair(n.Op, replacement, token.EQL, token.LEQ) ||
			boundPair(n.Op, replacement, token.NEQ, token.GTR)
	}
	return false
}

func boundPair(op, replacement, a, b token.Token) bool {
	return op == a && replacement == b || op == b && replacement == a
}

func (e *sourceEdits) exprAtMinBound(variable, bound ast.Expr) bool {
	info := e.pkg.TypesInfo
	tv := info.Types[bound]
	varTV := info.Types[variable]
	if tv.Value == nil || varTV.Type == nil {
		return false
	}
	basic, ok := varTV.Type.Underlying().(*types.Basic)
	if !ok {
		return false
	}
	if basic.Info()&types.IsString != 0 && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value) == ""
	}
	if basic.Info()&types.IsInteger == 0 || tv.Value.Kind() != constant.Int {
		return false
	}
	if constant.Sign(tv.Value) == 0 {
		if basic.Info()&types.IsUnsigned != 0 {
			return true
		}
		if call, ok := ast.Unparen(variable).(*ast.CallExpr); ok && isLenOrCap(call, info) {
			return true
		}
	}
	if lo, ok := fixedSignedMin(basic.Kind()); ok {
		if v, exact := constant.Int64Val(tv.Value); exact && v == lo {
			return true
		}
	}
	return false
}

func (e *sourceEdits) exprAtMaxBound(variable, bound ast.Expr) bool {
	info := e.pkg.TypesInfo
	tv := info.Types[bound]
	varTV := info.Types[variable]
	if tv.Value == nil || varTV.Type == nil {
		return false
	}
	basic, ok := varTV.Type.Underlying().(*types.Basic)
	if !ok || basic.Info()&types.IsInteger == 0 || tv.Value.Kind() != constant.Int {
		return false
	}
	if hi, ok := fixedUnsignedMax(basic.Kind()); ok {
		if v, exact := constant.Uint64Val(tv.Value); exact && v == hi {
			return true
		}
	}
	if hi, ok := fixedSignedMax(basic.Kind()); ok {
		if v, exact := constant.Int64Val(tv.Value); exact && v == hi {
			return true
		}
	}
	return false
}

func fixedSignedMin(kind types.BasicKind) (int64, bool) {
	switch kind {
	case types.Int8:
		return -128, true
	case types.Int16:
		return -32768, true
	case types.Int32:
		return -2147483648, true
	case types.Int64:
		return -9223372036854775808, true
	}
	return 0, false
}

func fixedSignedMax(kind types.BasicKind) (int64, bool) {
	switch kind {
	case types.Int8:
		return 127, true
	case types.Int16:
		return 32767, true
	case types.Int32:
		return 2147483647, true
	case types.Int64:
		return 9223372036854775807, true
	}
	return 0, false
}

func fixedUnsignedMax(kind types.BasicKind) (uint64, bool) {
	switch kind {
	case types.Uint8:
		return 255, true
	case types.Uint16:
		return 65535, true
	case types.Uint32:
		return 4294967295, true
	case types.Uint64:
		return 18446744073709551615, true
	}
	return 0, false
}

func (e *sourceEdits) joinsToken(pos token.Pos, original, replacement token.Token) bool {
	text := replacement.String()
	start := e.positions.Offset(pos)
	end := start + len(original.String())
	return start > 0 && joinsOperatorBytes(e.file.Data[start-1], text[0]) ||
		end < len(e.file.Data) && joinsOperatorBytes(text[len(text)-1], e.file.Data[end])
}

func joinsOperatorBytes(first, second byte) bool {
	switch [2]byte{first, second} {
	case [2]byte{'+', '+'}, [2]byte{'-', '-'}, [2]byte{'&', '&'}, [2]byte{'&', '^'},
		[2]byte{'|', '|'}, [2]byte{'<', '<'}, [2]byte{'>', '>'}, [2]byte{'<', '-'},
		[2]byte{'/', '*'}, [2]byte{'/', '/'}:
		return true
	}
	return false
}

func changesGrouping(n *ast.BinaryExpr, parent ast.Node, replacement token.Token) bool {
	if n.Op.Precedence() == replacement.Precedence() {
		return false
	}
	priority := replacement.Precedence()
	if left, ok := n.X.(*ast.BinaryExpr); ok && left.Op.Precedence() < priority {
		return true
	}
	if right, ok := n.Y.(*ast.BinaryExpr); ok && right.Op.Precedence() <= priority {
		return true
	}
	if p, ok := parent.(*ast.BinaryExpr); ok {
		return priority < p.Op.Precedence() || p.Y == n && priority == p.Op.Precedence()
	}
	return false
}

func (e *sourceEdits) unary(n *ast.UnaryExpr) {
	categorize := func(edit *Edit) {
		if edit != nil {
			edit.Category = operatorCategory(n.Op)
		}
	}
	switch n.Op {
	case token.NOT:
		// Keep grouping when the removed negation enclosed a comparison.
		if edit := e.replace(n, "remove-not", e.separated(n, e.text(n.X))); edit != nil {
			if site := e.probed[e.positions.Offset(n.OpPos)]; site != nil && site.Bool {
				edit.Site, edit.ArithOp = site, 1
			}
		}
	case token.ADD, token.SUB:
		replacement := token.SUB
		if n.Op == token.SUB {
			replacement = token.ADD
		}
		if e.joinsToken(n.OpPos, n.Op, replacement) {
			categorize(e.add(n.OpPos, n.OpPos+1, n.OpPos, "source-operator", " "+replacement.String()+" "))
		} else {
			categorize(e.operator(n.OpPos, n.Op, replacement))
		}
	case token.XOR:
		edited := *n
		edited.Op = token.AND
		if e.check(n.Pos(), &edited) {
			if e.joinsToken(n.OpPos, n.Op, token.AND) {
				categorize(e.add(n.OpPos, n.OpPos+1, n.OpPos, "source-operator", " & "))
			} else {
				categorize(e.operator(n.OpPos, n.Op, token.AND))
			}
		}
	}
}

func (e *sourceEdits) literal(n *ast.BasicLit, ancestors []ast.Node) {
	switch n.Kind {
	case token.STRING:
		value, err := strconv.Unquote(n.Value)
		if err == nil {
			var edit *Edit
			if value == "" {
				edit = e.replace(n, "string-literal", `"mutated"`)
			} else {
				edit = e.replace(n, "string-literal", `""`)
			}
			if edit != nil && isMessageStringLiteral(n, ancestors, e.pkg) {
				edit.Category = "messages"
			}
		}
	case token.INT:
		value := constant.MakeFromLiteral(n.Value, token.INT, 0)
		for _, delta := range []int64{-1, 1} {
			result := constant.BinaryOp(value, token.ADD, constant.MakeInt64(delta)).ExactString()
			if strings.HasPrefix(result, "-") {
				// A preceding unary minus must not form a decrement token.
				result = "(" + result + ")"
			}
			edit := e.add(n.Pos(), n.End(), n.Pos(), "integer-step", result)
			if site := e.pivots[e.positions.Offset(n.Pos())]; edit != nil && site != nil {
				domain := site.Domain
				// Route only replacements representable in the comparison's operand type.
				if delta < 0 && domain.Pivot > domain.Low || delta > 0 && domain.Pivot < domain.High {
					edit.Site, edit.Operator, edit.Shift = site, site.Op, int(delta)
					edit.Pivot = domain.Pivot + uint64(delta)
				}
			}
		}
	case token.FLOAT:
		value, err := strconv.ParseFloat(n.Value, 64)
		if err != nil {
			return
		}
		for _, delta := range []float64{-1, 1} {
			result := value + delta
			if math.IsInf(result, 0) || result == value {
				continue
			}
			text := strconv.FormatFloat(result, 'g', -1, 64)
			if !strings.ContainsAny(text, ".eE") {
				text += ".0"
			}
			if strings.HasPrefix(text, "-") {
				text = "(" + text + ")"
			}
			e.replace(n, "float-step", text)
		}
	}
}

func (e *sourceEdits) assign(n *ast.AssignStmt, ancestors []ast.Node) {
	if n.Tok == token.DEFINE {
		return
	}
	if !e.targeted {
		e.remove(n, ancestors[len(ancestors)-1])
	}
	if n.Tok == token.ASSIGN {
		if e.targeted {
			return
		}
		replacements := make([]string, len(n.Lhs))
		allBlank := true
		for i, expr := range n.Lhs {
			replacements[i] = "_"
			if name, ok := expr.(*ast.Ident); !ok || name.Name != "_" {
				allBlank = false
			}
		}
		if !allBlank {
			e.add(n.Lhs[0].Pos(), n.Lhs[len(n.Lhs)-1].End(), n.TokPos, "discard-assignment", strings.Join(replacements, ", "))
		}
		return
	}
	site := e.probed[e.positions.Offset(n.TokPos)]
	constZeroRHS := len(n.Rhs) == 1 && e.isIntegerConstant(n.Rhs[0], 0)
	for _, family := range compoundFamilies {
		if slices.Contains(family, n.Tok) {
			for _, replacement := range family {
				if e.targeted && !e.targetsAssignment(n, replacement, ancestors) {
					continue
				}
				if replacement == token.REM_ASSIGN && len(n.Lhs) == 1 && !e.rawSource && hasFloatType(e.pkg.TypesInfo.TypeOf(n.Lhs[0])) {
					continue // floats have no %
				}
				if replacement != n.Tok && !((n.Tok == token.ADD_ASSIGN || n.Tok == token.SUB_ASSIGN) && replacement == token.REM_ASSIGN) {
					edit := e.operator(n.TokPos, n.Tok, replacement)
					if edit != nil {
						edit.Category = operatorCategory(n.Tok)
					}
					if edit != nil && site != nil && site.Assign && !site.IncDec {
						if (replacement == token.QUO_ASSIGN || replacement == token.REM_ASSIGN) && constZeroRHS {
							continue
						}
						if repCode := compoundArithCode(replacement); repCode != 0 {
							edit.Site, edit.ArithOp = site, repCode
						}
					}
				}
			}
			if e.targeted {
				break
			}
			if edit := e.operator(n.TokPos, n.Tok, token.ASSIGN); edit != nil {
				edit.Category = operatorCategory(n.Tok)
				if site != nil && site.Assign && !site.IncDec {
					edit.Site, edit.ArithOp = site, 10
				}
			}
			break
		}
	}
}

func (e *sourceEdits) remove(node, parent ast.Node) {
	replacement := ""
	if _, labelled := parent.(*ast.LabeledStmt); labelled {
		replacement = ";"
	}
	e.replace(node, "statement-remove", replacement)
}

func (e *sourceEdits) caseBody(colon token.Pos, body []ast.Stmt) {
	if len(body) != 0 {
		e.add(colon+1, body[len(body)-1].End(), colon, "empty-case", " ")
	}
}

func (e *sourceEdits) condition(expr ast.Expr) {
	if expr == nil {
		return
	}
	e.boolean(expr, false, "condition-constant")
	e.boolean(expr, true, "condition-constant")
	e.negateCondition(expr)
}

func (e *sourceEdits) negateCondition(expr ast.Expr) {
	if edit := e.replace(expr, "condition-negation", "!("+e.text(expr)+")"); edit != nil {
		if site := e.comparison(expr); site != nil && !site.IsSchemata() && (!site.Float || site.Op == analysis.EQ || site.Op == analysis.NE) {
			edit.Site, edit.Operator = site, site.Op.Negate()
		} else if site := e.boolSite(expr); site != nil {
			edit.Site, edit.ArithOp = site, 1
		} else if site := e.logicSite(expr); site != nil {
			edit.Site, edit.ArithOp = site, 4
		}
	}
}

func (e *sourceEdits) boolean(node ast.Node, value bool, kind string) *Edit {
	name := strconv.FormatBool(value)
	text := name
	if !e.nameAvailable(node.Pos(), name) {
		text = "(0 != 0)"
		if value {
			text = "(0 == 0)"
		}
	}
	if expr, ok := node.(ast.Expr); ok {
		if current := e.pkg.TypesInfo.Types[expr].Value; current != nil &&
			current.Kind() == constant.Bool && constant.BoolVal(current) == value {
			return nil
		}
	}
	edit := e.replace(node, kind, e.separated(node, text))
	if expr, ok := node.(ast.Expr); edit != nil && ok {
		if kind == "boolean-literal" {
			if site := e.boolSite(expr); site != nil {
				edit.Site, edit.ArithOp = site, 1
			}
		} else if kind == "condition-constant" || kind == "return-boolean" || kind == "error-check" {
			// These source edits drop both operands. A parameter or literal read cannot panic
			// and using only those operands avoids introducing an unused local or import.
			if site := e.comparison(expr); site != nil && !site.IsSchemata() && site.CanDropOperands && e.separatesBoolean(edit) && kind != "error-check" {
				edit.Site = site
				edit.Operator = analysis.AlwaysFalse
				if value {
					edit.Operator = analysis.AlwaysTrue
				}
			} else if site := e.boolSite(expr); site != nil && site.CanDropOperands && e.separatesBoolean(edit) {
				edit.Site = site
				edit.ArithOp = 2
				if value {
					edit.ArithOp = 3
				}
			} else if site := e.logicSite(expr); site != nil && site.CanDropOperands && e.separatesBoolean(edit) && kind != "error-check" {
				edit.Site = site
				edit.ArithOp = 5
				if value {
					edit.ArithOp = 6
				}
			}
		}
	}
	return edit
}

// separated puts text, the replacement of node, in parentheses if it would join
// with the word in front of it, as in return(p).
func (e *sourceEdits) separated(node ast.Node, text string) string {
	if followsIdentifierByte(e.file.Data, e.positions.Offset(node.Pos())) && followsIdentifierByte([]byte(text), 1) {
		return "(" + text + ")"
	}
	return text
}

func (e *sourceEdits) separatesBoolean(edit *Edit) bool {
	// A parenthesized condition or return value can directly follow its keyword.
	// A bare boolean identifier would instead join with that keyword.
	return edit.After[0] == '(' || !followsIdentifierByte(e.file.Data, edit.Start)
}

func (e *sourceEdits) comparison(expr ast.Expr) *Site {
	if comparison, ok := ast.Unparen(expr).(*ast.BinaryExpr); ok {
		return e.probed[e.positions.Offset(comparison.OpPos)]
	}
	return nil
}

func (e *sourceEdits) boolSite(expr ast.Expr) *Site {
	unparen := ast.Unparen(expr)
	var pos token.Pos
	switch n := unparen.(type) {
	case *ast.BinaryExpr:
		pos = n.OpPos
	case *ast.UnaryExpr:
		pos = n.OpPos
	case *ast.Ident:
		pos = n.Pos()
	default:
		pos = unparen.Pos()
	}
	if site := e.probed[e.positions.Offset(pos)]; site != nil && site.Bool &&
		site.Start == e.positions.Offset(unparen.Pos()) && site.End == e.positions.Offset(unparen.End()) {
		return site
	}
	return nil
}

func (e *sourceEdits) logicSite(expr ast.Expr) *Site {
	if bin, ok := ast.Unparen(expr).(*ast.BinaryExpr); ok && (bin.Op == token.LAND || bin.Op == token.LOR) {
		if site := e.probed[e.positions.Offset(bin.OpPos)]; site != nil && site.Logic {
			return site
		}
	}
	return nil
}

func (e *sourceEdits) builtin(id *ast.Ident, name string) bool {
	return id.Name == name && ((e.rawSource && e.nameAvailable(id.Pos(), name)) ||
		e.pkg.TypesInfo.Uses[id] == types.Universe.Lookup(name))
}

func (e *sourceEdits) nameAvailable(pos token.Pos, name string) bool {
	if e.rawSource {
		return e.pkg.Types.Scope().Lookup(name) == nil
	}
	if scope := e.pkg.Types.Scope().Innermost(pos); scope != nil {
		_, obj := scope.LookupParent(name, pos)
		return obj == types.Universe.Lookup(name)
	}
	return false
}

func (e *sourceEdits) errorAndNil(err, nilExpr ast.Expr) bool {
	id, ok := ast.Unparen(nilExpr).(*ast.Ident)
	typ := e.pkg.TypesInfo.TypeOf(err)
	errorInterface := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
	return ok && e.builtin(id, "nil") && typ != nil && types.Implements(typ, errorInterface)
}

func (e *sourceEdits) returns(n *ast.ReturnStmt, ancestors []ast.Node) {
	var results *ast.FieldList
	var found bool
	for i := len(ancestors) - 1; i >= 0 && !found; i-- {
		switch fn := ancestors[i].(type) {
		case *ast.FuncDecl:
			results, found = fn.Type.Results, true
		case *ast.FuncLit:
			results, found = fn.Type.Results, true
		}
	}
	if results == nil || results.NumFields() != len(n.Results) {
		return
	}
	offset := 0
	for _, field := range results.List {
		count := max(1, len(field.Names))
		typ := e.pkg.TypesInfo.TypeOf(field.Type)
		for i, result := range n.Results[offset : offset+count] {
			if e.targeted && !e.targetsReturn(result, typ) {
				continue
			}
			e.returnValue(result, field.Type, typ)
			if last := len(e.file.Edits) - 1; last >= 0 {
				if edit := &e.file.Edits[last]; edit.Kind == "return-nil" && edit.Start == e.positions.Offset(result.Pos()) && edit.Site == nil {
					e.wrapReturn(edit, n, offset+i, typ, ancestors)
				}
			}
		}
		offset += count
	}
}

func (e *sourceEdits) returnValue(expr, typeExpr ast.Expr, typ types.Type) {
	if typ == nil {
		if id, ok := typeExpr.(*ast.Ident); ok {
			obj := e.pkg.Types.Scope().Lookup(id.Name)
			if obj == nil {
				obj = types.Universe.Lookup(id.Name)
			}
			if name, ok := obj.(*types.TypeName); ok {
				typ = name.Type()
			}
		}
		if typ == nil {
			e.returnTypedZero(expr, typeExpr)
			return
		}
	}
	if basic, ok := typ.Underlying().(*types.Basic); ok {
		switch {
		case basic.Info()&types.IsBoolean != 0:
			e.boolean(expr, true, "return-boolean")
			e.boolean(expr, false, "return-boolean")
			return
		case basic.Info()&types.IsNumeric != 0:
			value := e.pkg.TypesInfo.Types[expr].Value
			if value == nil || !constant.Compare(value, token.EQL, constant.MakeInt64(0)) {
				e.replace(expr, "return-zero", e.separated(expr, "0"))
			}
			return
		case basic.Info()&types.IsString != 0:
			value := e.pkg.TypesInfo.Types[expr].Value
			if value == nil || constant.StringVal(value) != "" {
				e.replace(expr, "return-zero", `""`)
			}
			return
		}
	}
	if _, boxed := typ.Underlying().(*types.Interface); boxed {
		if literal, ok := ast.Unparen(expr).(*ast.BasicLit); ok {
			switch literal.Kind {
			case token.INT, token.FLOAT:
				e.replace(expr, "return-zero", e.separated(expr, "0"))
			case token.STRING:
				e.replace(expr, "return-zero", `""`)
			}
		}
	}
	if types.AssignableTo(types.Typ[types.UntypedNil], typ) && e.nameAvailable(expr.Pos(), "nil") {
		if id, ok := ast.Unparen(expr).(*ast.Ident); !ok || !e.builtin(id, "nil") {
			e.replace(expr, "return-nil", e.separated(expr, "nil"))
		}
		return
	}
	if composite, ok := ast.Unparen(expr).(*ast.CompositeLit); ok && len(composite.Elts) == 0 &&
		!types.AssignableTo(types.Typ[types.UntypedNil], typ) {
		return
	}
	e.returnTypedZero(expr, typeExpr)
}

func (e *sourceEdits) returnTypedZero(expr, typeExpr ast.Expr) {
	zero := "*new(" + e.text(typeExpr) + ")"
	if e.nameAvailable(expr.Pos(), "new") {
		e.replace(expr, "return-zero", zero)
		return
	}
	e.replace(expr, "return-zero", "(func() (_ "+e.text(typeExpr)+") { return })()")
}

func (e *sourceEdits) errorf(n *ast.CallExpr) {
	var name string
	switch fn := n.Fun.(type) {
	case *ast.Ident:
		name = fn.Name
	case *ast.SelectorExpr:
		name = fn.Sel.Name
	}
	if name != "Errorf" {
		return
	}
	for _, arg := range n.Args {
		literal, ok := arg.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			continue
		}
		for i := 0; i+1 < len(literal.Value); i++ {
			if literal.Value[i] != '%' {
				continue
			}
			if literal.Value[i+1] == 'w' {
				pos := literal.Pos() + token.Pos(i)
				e.add(pos, pos+2, pos, "errorf-unwrap", "%v")
			}
			i++
		}
		break
	}
}

func (e *sourceEdits) check(pos token.Pos, expression ast.Expr) bool {
	return e.rawSource || types.CheckExpr(e.pkg.Fset, e.pkg.Types, pos, expression, nil) == nil
}

func isMessageStringLiteral(n *ast.BasicLit, ancestors []ast.Node, pkg *packages.Package) bool {
	var child ast.Node = n
	for i := len(ancestors) - 1; i >= 0; i-- {
		parent := ancestors[i]
		switch p := parent.(type) {
		case *ast.ParenExpr:
			child = p
			continue
		case *ast.BinaryExpr:
			if p.Op == token.ADD {
				child = p
				continue
			}
			return false
		case *ast.CallExpr:
			argIdx := -1
			for idx, arg := range p.Args {
				if ast.Node(arg) == child {
					argIdx = idx
					break
				}
			}
			if argIdx < 0 {
				return false
			}
			return isMessageCallArg(p, argIdx, pkg)
		default:
			return false
		}
	}
	return false
}

func isMessageCallArg(call *ast.CallExpr, argIdx int, pkg *packages.Package) bool {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name == "panic" && argIdx == 0
	case *ast.SelectorExpr:
		name := fn.Sel.Name
		var pkgPath string
		if pkg != nil && pkg.TypesInfo != nil {
			if obj := pkg.TypesInfo.Uses[fn.Sel]; obj != nil && obj.Pkg() != nil {
				pkgPath = obj.Pkg().Path()
			}
		}
		if pkgPath == "" {
			if id, ok := fn.X.(*ast.Ident); ok {
				switch id.Name {
				case "errors", "fmt", "log":
					pkgPath = id.Name
				case "slog":
					pkgPath = "log/slog"
				}
			}
		}
		switch pkgPath {
		case "errors":
			return name == "New" && argIdx == 0
		case "fmt":
			switch name {
			case "Errorf", "Printf":
				return argIdx == 0
			case "Fprintf":
				return argIdx == 1
			case "Print", "Println":
				return true
			case "Fprint", "Fprintln":
				return argIdx >= 1
			}
			return false
		case "log":
			switch name {
			case "Printf", "Fatalf", "Panicf":
				return argIdx == 0
			case "Print", "Println", "Fatal", "Fatalln", "Panic", "Panicln":
				return true
			}
			return false
		case "log/slog":
			switch name {
			case "Debug", "Info", "Warn", "Error":
				return argIdx == 0 || isSlogKeyArg(call.Args, 1, argIdx, pkg)
			case "DebugContext", "InfoContext", "WarnContext", "ErrorContext":
				return argIdx == 1 || isSlogKeyArg(call.Args, 2, argIdx, pkg)
			case "Log":
				return argIdx == 2 || isSlogKeyArg(call.Args, 3, argIdx, pkg)
			case "LogAttrs":
				return argIdx == 2
			case "With":
				return isSlogKeyArg(call.Args, 0, argIdx, pkg)
			case "Group":
				return argIdx == 0 || isSlogKeyArg(call.Args, 1, argIdx, pkg)
			case "String", "Int", "Int64", "Uint64", "Float64", "Bool", "Time", "Duration", "Any", "GroupAttrs", "WithGroup":
				return argIdx == 0
			}
			return false
		}
		// Third-party logger / error wrapping libraries: match format-string or known logger package paths only.
		if isKnownLoggerPkg(pkgPath) {
			switch name {
			case "Debug", "Debugf", "Debugw", "Info", "Infof", "Infow",
				"Warn", "Warnf", "Warning", "Warningf", "Warnw",
				"Error", "Errorf", "Errorw", "Fatal", "Fatalf", "Fatalln",
				"Panic", "Panicf", "Panicln", "DPanic", "DPanicf", "Trace", "Tracef":
				return argIdx == 0
			case "DebugContext", "InfoContext", "WarnContext", "ErrorContext":
				return argIdx == 1
			case "Wrap", "Wrapf", "WithMessage", "WithMessagef":
				return argIdx == 1
			}
		}
		switch name {
		case "Errorf", "Debugf", "Infof", "Warnf", "Warningf", "Fatalf", "Panicf", "DPanicf", "Tracef":
			return argIdx == 0
		}
	}
	return false
}

func isKnownLoggerPkg(pkgPath string) bool {
	return strings.Contains(pkgPath, "go.uber.org/zap") ||
		strings.Contains(pkgPath, "github.com/rs/zerolog") ||
		strings.Contains(pkgPath, "github.com/sirupsen/logrus") ||
		strings.Contains(pkgPath, "github.com/pkg/errors")
}

func isSlogKeyArg(args []ast.Expr, firstAttrIdx, argIdx int, pkg *packages.Package) bool {
	if argIdx < firstAttrIdx || argIdx >= len(args) {
		return false
	}
	for i := firstAttrIdx; i < len(args); {
		if isSlogAttrArg(args[i], pkg) || isNonStringSlogArg(args[i], pkg) {
			if i == argIdx {
				return false
			}
			i++
			continue
		}
		if i == argIdx {
			// A trailing lone string has no paired value; slog treats it as a !BADKEY value, not a key.
			return i+1 < len(args)
		}
		i += 2
	}
	return false
}

func isNonStringSlogArg(expr ast.Expr, pkg *packages.Package) bool {
	if pkg == nil || pkg.TypesInfo == nil {
		return false
	}
	tv, ok := pkg.TypesInfo.Types[expr]
	if !ok || tv.Type == nil {
		return false
	}
	// slog checks x.(string), so named string types are treated as non-string (!BADKEY) single args.
	basic, ok := tv.Type.(*types.Basic)
	if !ok {
		return true
	}
	return basic.Kind() != types.String && basic.Kind() != types.UntypedString
}

func isSlogAttrArg(expr ast.Expr, pkg *packages.Package) bool {
	if pkg != nil && pkg.TypesInfo != nil {
		if tv, ok := pkg.TypesInfo.Types[expr]; ok && tv.Type != nil {
			if named, ok := tv.Type.(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil {
				if named.Obj().Pkg().Path() == "log/slog" && named.Obj().Name() == "Attr" {
					return true
				}
			}
		}
	}
	// Fallback when type info is unavailable: detect slog.<AttrConstructor>(...) calls.
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); ok && id.Name == "slog" {
		switch sel.Sel.Name {
		case "String", "Int", "Int64", "Uint64", "Float64", "Bool", "Time", "Duration", "Any", "Group":
			return true
		}
	}
	return false
}
