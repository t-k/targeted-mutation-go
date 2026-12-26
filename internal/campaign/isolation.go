package campaign

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

// Inspect the whole directory, including both test packages. Extra build
// variants may prevent proof, but must never hide a dependency.
func analyzePackageIsolation(pkgs []target.Package) map[string]bool {
	result := make(map[string]bool)
	imp := importer.Default()
	for _, pkg := range pkgs {
		if _, seen := result[pkg.Path]; seen {
			result[pkg.Path] = false
			continue
		}
		result[pkg.Path] = pkg.Path != "" && isolatedDirectory(pkg, imp)
	}
	return result
}

func isolatedDirectory(pkg target.Package, imp types.Importer) bool {
	entries, err := os.ReadDir(pkg.Dir)
	if err != nil {
		return false
	}
	fs := token.NewFileSet()
	groups := map[string][]*ast.File{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		switch filepath.Ext(name) {
		case ".sx", ".s", ".S", ".c", ".cc", ".cpp", ".cxx", ".syso", ".swig", ".swigcxx", ".m", ".f", ".F", ".for", ".f90":
			return false
		case ".go":
		default:
			continue
		}
		file, err := parser.ParseFile(fs, filepath.Join(pkg.Dir, name), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return false
		}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return false
			}
			switch path {
			case "testing", "math", "math/bits", "slices", "cmp", "strings", "strconv", "unicode", "unicode/utf8", "unicode/utf16":
			default:
				return false
			}
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				// Reject even read-only globals to avoid reasoning about mutable aliases.
				if d.Tok == token.VAR {
					return false
				}
			case *ast.FuncDecl:
				if d.Body == nil || d.Name.Name == "init" || d.Name.Name == "TestMain" {
					return false
				}
			}
		}
		groups[file.Name.Name] = append(groups[file.Name.Name], file)
	}
	for name, files := range groups {
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Types: map[ast.Expr]types.TypeAndValue{}}
		cfg := types.Config{Importer: imp}
		if _, err := cfg.Check(pkg.Path+"/"+name, fs, files, info); err != nil {
			return false
		}
		for _, file := range files {
			if !isolatedSyntax(file, info) {
				return false
			}
		}
	}
	return len(groups) > 0
}

func isolatedSyntax(file *ast.File, info *types.Info) bool {
	for _, group := range file.Comments {
		for _, c := range group.List {
			if strings.HasPrefix(c.Text, "//go:") && !strings.HasPrefix(c.Text, "//go:build ") && !strings.HasPrefix(c.Text, "//go:build\t") {
				return false
			}
		}
	}
	safe := true
	ast.Inspect(file, func(node ast.Node) bool {
		if !safe {
			return false
		}
		switch n := node.(type) {
		case *ast.GoStmt, *ast.SelectStmt:
			safe = false
		case *ast.RangeStmt:
			typ := info.TypeOf(n.X)
			if typ == nil {
				safe = false
				return false
			}
			_, param := types.Unalias(typ).(*types.TypeParam)
			_, unordered := typ.Underlying().(*types.Map)
			safe = !param && !unordered
		case *ast.Ident:
			obj := info.Uses[n]
			if obj == nil {
				break
			}
			if obj.Pkg() == nil {
				safe = obj != types.Universe.Lookup("print") && obj != types.Universe.Lookup("println")
			} else if v, ok := obj.(*types.Var); ok && v.Parent() == v.Pkg().Scope() {
				safe = false
			} else if obj.Pkg().Path() == "testing" {
				// Check references, including method values and dot imports, before
				// they can escape through callbacks.
				switch obj.Name() {
				case "T", "Run", "Helper", "Error", "Errorf", "Fatal", "Fatalf", "Fail", "FailNow", "Failed", "Log", "Logf", "Skip", "Skipf", "SkipNow", "Skipped":
				default:
					safe = false
				}
			}
		case *ast.InterfaceType:
			// A structural interface could conceal the concrete testing method.
			safe = len(n.Methods.List) == 0
		}
		return safe
	})
	return safe
}

// The log belongs to one campaign and is shared by its serial session copies.
// Compute the proof only when a parallel phase actually has kills to confirm.
func (s *session) prepareIsolation() {
	c := s.collisions
	if c == nil || len(s.testOverlays) != 0 || len(s.virtualDirs) != 0 || strings.Contains(s.env.GOFLAGS, "overlay") || len(s.testPackages) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isolatedPkgs == nil && c.changed == 0 && len(c.tests) == 0 {
		c.isolatedPkgs = analyzePackageIsolation(s.testPackages)
	}
}

func (s *session) isKillIsolated(r *sourceResult) bool {
	c := s.collisions
	if c == nil || len(s.testOverlays) != 0 || len(s.virtualDirs) != 0 || strings.Contains(s.env.GOFLAGS, "overlay") {
		return false
	}
	if r.finding.Status != "killed" || len(r.finding.Packages) == 0 || r.timedOutKilled || strings.HasPrefix(r.finding.Detail, crashKillDetail) {
		return false
	}
	if r.unattributed || len(r.culprits) != 0 || len(r.leaked) != 0 || r.signalKilled || r.deadlineExceeded {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.changed != 0 || c.crashed != 0 || len(c.tests) != 0 {
		return false
	}
	if r.failedPkg != "" && !slices.Contains(r.finding.Packages, r.failedPkg) {
		return false
	}
	for _, pkg := range r.finding.Packages {
		if pkg == "" || !c.isolatedPkgs[pkg] || s.subprocessTestedPkgs[pkg] {
			return false
		}
	}
	return true
}
