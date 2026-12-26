package target

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
)

const MaxBatchBytes = 8 << 20

type Batch struct {
	prefix   string
	excluded map[string]bool
}

// NewBatch follows identifiers conservatively, including method selectors and
// references from internal tests. Ambiguous names exclude every matching function.
func NewBatch(pkg Package) *Batch {
	entries, err := os.ReadDir(pkg.Dir)
	if err != nil {
		return nil
	}
	fs := token.NewFileSet()
	var trees []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(pkg.Dir, name))
		if err != nil {
			return nil
		}
		tree, err := parser.ParseFile(fs, name, data, parser.SkipObjectResolution)
		if err != nil {
			return nil
		}
		if tree.Name.Name == pkg.Name {
			trees = append(trees, tree)
		}
	}
	return newBatch(pkg.Prefix, fs, trees)
}

func batchFuncKey(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := ast.Unparen(fn.Recv.List[0].Type)
	if ptr, ok := recv.(*ast.StarExpr); ok {
		recv = ast.Unparen(ptr.X)
	}
	switch t := recv.(type) {
	case *ast.IndexExpr:
		recv = t.X
	case *ast.IndexListExpr:
		recv = t.X
	}
	return types.ExprString(recv) + "." + fn.Name.Name
}

func newBatch(prefix string, fs *token.FileSet, trees []*ast.File) *Batch {
	if prefix == "" {
		prefix = "tmtGo"
	}
	// Imports need not be available. Only trust references resolved to a
	// concrete declaration in these trees, falling back to all namesakes.
	info := types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	redeclared := false
	cfg := types.Config{Error: func(err error) {
		if strings.Contains(err.Error(), "redeclared") || strings.Contains(err.Error(), "already declared") {
			redeclared = true
		}
	}}
	_, _ = cfg.Check("batch", fs, trees, &info)
	// Platform-specific declarations may resolve selectors to the wrong receiver.
	if redeclared {
		info.Uses = nil
	}
	keys := map[*types.Func]string{}
	names := map[string][]string{}
	funcs := map[string][]ast.Node{}
	var pending []ast.Node
	for _, tree := range trees {
		ast.Inspect(tree, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				for strings.HasPrefix(id.Name, prefix) {
					prefix += "X"
				}
			}
			return true
		})
		for _, decl := range tree.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				if d.Tok == token.VAR {
					pending = append(pending, d)
				}
			case *ast.FuncDecl:
				if d.Body != nil {
					key := batchFuncKey(d)
					funcs[key] = append(funcs[key], d.Body)
					names[d.Name.Name] = append(names[d.Name.Name], key)
					if f, ok := info.Defs[d.Name].(*types.Func); ok {
						keys[f] = key
					}
				}
			}
		}
	}
	excluded := map[string]bool{}
	exclude := func(key string) {
		if !excluded[key] {
			excluded[key] = true
			pending = append(pending, funcs[key]...)
		}
	}
	for len(pending) > 0 {
		n := pending[0]
		pending = pending[1:]
		ast.Inspect(n, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if f, ok := info.Uses[id].(*types.Func); ok && keys[f.Origin()] != "" {
					exclude(keys[f.Origin()])
				} else {
					for _, key := range names[id.Name] {
						exclude(key)
					}
				}
			}
			return true
		})
	}
	return &Batch{prefix, excluded}
}

// Runtime reads the selector even when a package initializer calls a mutant before init.
func (b *Batch) Runtime(pkg string) []byte {
	return []byte("package " + pkg + "\n" + strings.ReplaceAll(`
import (tmtOS "os"; tmtStrconv "strconv"; tmtAtomic "sync/atomic")
var tmtBatchSelection int64
func init(){ tmtBatchMutantID() }
func tmtBatchMutantID() int {
 if id:=tmtAtomic.LoadInt64(&tmtBatchSelection); id!=0 { return int(id-1) }
 n,_:=tmtStrconv.Atoi(tmtOS.Getenv("TMT_GO_BATCH_MUTANT"))
 tmtAtomic.CompareAndSwapInt64(&tmtBatchSelection,0,int64(n)+1)
 return int(tmtAtomic.LoadInt64(&tmtBatchSelection)-1)
}
`, "tmt", b.prefix))
}

func batchSafe(fn *ast.FuncDecl, tf *token.File, src []byte) bool {
	if fn.Body == nil || fn.Type.TypeParams != nil {
		return false
	}
	start := fn.Pos()
	if fn.Doc != nil {
		start = fn.Doc.Pos()
	}
	names := map[string]bool{}
	for _, fields := range []*ast.FieldList{fn.Recv, fn.Type.Params, fn.Type.Results} {
		if fields != nil {
			for _, f := range fields.List {
				for _, id := range f.Names {
					names[id.Name] = id.Name != "_"
				}
			}
		}
	}
	for _, stmt := range fn.Body.List {
		if a, ok := stmt.(*ast.AssignStmt); ok && a.Tok == token.DEFINE {
			for _, lhs := range a.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && names[id.Name] {
					return false
				}
			}
		}
	}
	text := src[tf.Offset(start):tf.Offset(fn.End())]
	for _, marker := range []string{"//go:", "//line", "/*line"} {
		if bytes.Contains(text, []byte(marker)) {
			return false
		}
	}
	safe := true
	ast.Inspect(fn, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.IndexExpr, *ast.IndexListExpr:
			if n.Pos() < fn.Name.Pos() {
				safe = false
			}
		case *ast.LabeledStmt, *ast.FuncLit:
			safe = false
		case *ast.BranchStmt:
			if v.Tok == token.GOTO {
				safe = false
			}
		}
		return safe
	})
	return safe
}

// BatchSchemata generates a standalone single-file batch.
func BatchSchemata(src []byte, edits []*Edit, ids map[*Edit]int) []byte {
	return (*Batch)(nil).Schemata(src, edits, ids, false, MaxBatchBytes)
}

// Schemata assigns consecutive IDs across files in one package. Each call
// receives edits for one file and returns nil when it needs no overlay.
func (b *Batch) Schemata(src []byte, edits []*Edit, ids map[*Edit]int, diagnose bool, limit int) []byte {
	if len(src) > limit || bytes.Contains(src, []byte("//line")) || bytes.Contains(src, []byte("/*line")) {
		return nil
	}
	fs := token.NewFileSet()
	tree, err := parser.ParseFile(fs, "", src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	if b == nil {
		b = newBatch("", fs, []*ast.File{tree})
	}
	tf := fs.File(tree.Pos())
	remaining := limit - len(src)
	var out bytes.Buffer
	last := 0
	for _, d := range tree.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || b.excluded[batchFuncKey(fn)] || !batchSafe(fn, tf, src) {
			continue
		}
		lo, hi := tf.Offset(fn.Body.Lbrace)+1, tf.Offset(fn.Body.Rbrace)
		if hi-lo > 64<<10 {
			continue
		}
		pos := fs.PositionFor(fn.Body.Lbrace, false)
		end := fs.PositionFor(fn.Body.Rbrace, false)
		reset := ""
		if diagnose {
			reset = "tmt-batch-default.go"
		}
		header := "switch " + b.prefix + "BatchMutantID(){\n"
		def := fmt.Sprintf("/*line %s:%d:%d*/default:\n/*line %s:%d:%d*/", reset, pos.Line, pos.Column+1, reset, pos.Line, pos.Column+1)
		tail := fmt.Sprintf("\n}\n/*line %s:%d:%d*/", reset, end.Line, end.Column)
		count := 0
		for _, e := range edits {
			if count == 500 {
				break
			}
			if e.Site != nil || e.StaticNonViable() != "" || e.Start < lo || e.End > hi || e.End < e.Start || ids[e] != 0 {
				continue
			}
			id := len(ids) + 1
			name := ""
			if diagnose {
				name = fmt.Sprintf("tmt-batch-%d.go", id)
			}
			arm := fmt.Sprintf("case %d:\n/*line %s:%d:%d*/", id, name, pos.Line, pos.Column+1)
			cost := len(arm) + hi - lo - (e.End - e.Start) + len(e.After) + 1
			if count == 0 {
				cost += len(header) + len(def) + len(tail)
			}
			if cost > remaining {
				continue
			}
			remaining -= cost
			if count == 0 {
				out.Write(src[last:lo])
				out.WriteString(header)
			}
			count++
			ids[e] = id
			out.WriteString(arm)
			out.Write(src[lo:e.Start])
			out.WriteString(e.After)
			out.Write(src[e.End:hi])
			out.WriteByte('\n')
		}
		if count > 0 {
			out.WriteString(def)
			out.Write(src[lo:hi])
			out.WriteString(tail)
			last = hi
		}
	}
	if last == 0 {
		return nil
	}
	out.Write(src[last:])
	return out.Bytes()
}
