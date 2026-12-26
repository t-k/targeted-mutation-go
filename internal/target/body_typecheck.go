package target

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"strings"
)

// StaticNonViable reports the reason for a static non-viable edit.
// A successful check does not prove that the edited package builds.
func (edit Edit) StaticNonViable() string {
	if edit.MissingReturn {
		return "missing return"
	}
	if !edit.BodyTypeError {
		return ""
	}
	if edit.Kind == "empty-block" || edit.Kind == "empty-case" {
		return "missing return"
	}
	return "function body type error"
}

func (e *sourceEdits) checkBodies(tree *ast.File) {
	if e.rawSource || e.pkg == nil || e.pkg.Types == nil || e.pkg.Fset == nil || e.pkg.IllTyped {
		return
	}
	for name := range e.testDecls {
		if types.Universe.Lookup(name) != nil || e.pkg.Types.Scope().Lookup(name) != nil {
			return
		}
	}
	// CheckExpr uses the default gc/amd64 sizes.
	if sizes := e.pkg.TypesSizes; sizes == nil && strconv.IntSize != 64 || sizes != nil && (sizes.Sizeof(types.Typ[types.Int]) != 8 || sizes.Alignof(types.Typ[types.Int64]) != 8) {
		return
	}
	for _, decl := range tree.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Type.TypeParams != nil || fn.Body.End()-fn.Body.Pos() > 64<<10 || !simpleBody(fn) {
			continue
		}
		start, end := e.positions.Offset(fn.Body.Lbrace)+1, e.positions.Offset(fn.Body.Rbrace)
		indices := make([]int, 0)
		for i, edit := range e.file.Edits {
			if edit.Start >= start && edit.End <= end {
				indices = append(indices, i)
				if len(indices) > 500 {
					break
				}
			}
		}
		if len(indices) > 500 {
			continue
		}
		checked := false
		for _, i := range indices {
			edit := &e.file.Edits[i]
			if edit.Site != nil || edit.MissingReturn || edit.BodyTypeError {
				continue
			}
			if !checked {
				if e.literalError(tree.Pos(), fn, e.text(fn.Body)) != nil {
					break
				}
				checked = true
			}
			body := string(e.file.Data[start-1:edit.Start]) + edit.After + string(e.file.Data[edit.End:end+1])
			err, ok := e.literalError(tree.Pos(), fn, body).(types.Error)
			if !ok {
				continue
			}
			msg := err.Msg
			if strings.Contains(msg, "not used") {
				// The compiler path can repair unused declarations.
				continue
			}
			edit.BodyTypeError = msg == "missing return" ||
				strings.Contains(msg, " overflows ") ||
				strings.HasPrefix(msg, "cannot use ") && strings.Contains(msg, " as ") ||
				strings.HasPrefix(msg, "invalid operation: ") || strings.HasPrefix(msg, "cannot take address of ") ||
				strings.HasPrefix(msg, "constant ") && strings.Contains(msg, "truncated") ||
				strings.HasPrefix(msg, "cannot convert ") && strings.Contains(msg, "constant")
		}
	}
}

func simpleBody(fn *ast.FuncDecl) bool {
	if fn.Recv != nil {
		typ := ast.Unparen(fn.Recv.List[0].Type)
		if ptr, ok := typ.(*ast.StarExpr); ok {
			typ = ast.Unparen(ptr.X)
		}
		if _, ok := typ.(*ast.Ident); !ok {
			return false
		}
	}
	for node := range ast.Preorder(fn.Body) {
		switch n := node.(type) {
		case *ast.LabeledStmt:
			return false
		case *ast.BranchStmt:
			if n.Tok == token.GOTO {
				return false
			}
		}
	}
	return true
}

func (e *sourceEdits) literalError(pos token.Pos, fn *ast.FuncDecl, body string) error {
	src := "func" + string(e.file.Data[e.positions.Offset(fn.Type.Params.Pos()):e.positions.Offset(fn.Body.Pos())]) + body
	fs := e.pkg.Fset
	expr, err := parser.ParseExprFrom(fs, "", src, parser.SkipObjectResolution)
	if expr != nil && expr.Pos().IsValid() {
		defer fs.RemoveFile(fs.File(expr.Pos()))
	}
	if err != nil {
		return err
	}
	lit, ok := expr.(*ast.FuncLit)
	if !ok {
		return errors.New("expected function literal")
	}
	if fn.Recv != nil {
		recv := *fn.Recv.List[0]
		if len(recv.Names) == 0 && lit.Type.Params.NumFields() > 0 && len(lit.Type.Params.List[0].Names) > 0 {
			recv.Names = []*ast.Ident{ast.NewIdent("_")}
		}
		if len(recv.Names) > 0 {
			lit.Type.Params.List = append([]*ast.Field{&recv}, lit.Type.Params.List...)
		}
	}
	// Resolve names at the package clause, outside all function scopes.
	return types.CheckExpr(fs, e.pkg.Types, pos, lit, nil)
}
