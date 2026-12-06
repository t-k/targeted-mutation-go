package target

import (
	"go/ast"
	"go/token"
)

// DeclarationOwners returns the top-level declaration ranges of a parsed file,
// in source order. Callers use it to build line-shift-stable identity anchors
// for files that have no mutation sites (e.g. --undo-changes revert targets).
func DeclarationOwners(fset *token.FileSet, tree *ast.File, data []byte) []Declaration {
	return declarationOwners(tree, fset.File(tree.Pos()), data)
}
