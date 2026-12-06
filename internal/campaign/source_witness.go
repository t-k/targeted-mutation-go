package campaign

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

// SourceWitness is a test verified against the original source and a source edit.
type SourceWitness struct {
	Call          string `json:"call"`
	Original      string `json:"original"`
	Mutated       string `json:"mutated"`
	Code          string `json:"code"`
	SuggestedFile string `json:"suggested_file,omitempty"`
	Verified      bool   `json:"verified"`
}

const sourceWitnessEnvironment = "TMT_GO_SOURCE_WITNESS_OUTPUT"

type sourceWitnessTrial struct {
	test, file, marker string
	buildConstraint    string
	pkg                target.Package
	idents             shadowedIdents
}

func (s *session) sourceWitness(ctx context.Context, job sourceJob) (*SourceWitness, error) {
	return s.sourceWitnessWithCalls(ctx, job, sourceWitnessCalls(job))
}

func (s *session) sourceWitnessWithCalls(ctx context.Context, job sourceJob, calls []string) (*SourceWitness, error) {
	if len(calls) == 0 {
		return nil, ctx.Err()
	}
	var trial sourceWitnessTrial
	for _, pkg := range s.packages {
		if slices.Contains(pkg.Paths, job.edit.File) {
			trial.pkg = pkg
			break
		}
	}
	if trial.pkg.Path == "" {
		return nil, nil
	}
	trial.idents = packageShadowedIdents(trial.pkg.Dir, job.source)
	trial.buildConstraint = sourceBuildConstraint(job.edit.File, job.source)
	dir, err := os.MkdirTemp(s.scratch, "source-witness-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	unique := hex.EncodeToString(nonce[:])
	trial.test = "TestTmtSourceWitness" + unique
	trial.file = filepath.Join(trial.pkg.Dir, "tmt_source_witness_"+unique+"_test.go")
	trial.marker = "source-witness-assertion-" + unique
	if _, err := os.Lstat(trial.file); !os.IsNotExist(err) {
		return nil, fmt.Errorf("synthetic source witness path is occupied: %s", trial.file)
	}
	original := target.Replacement{Path: job.edit.File, Data: job.source}
	mutated := job.materialize()
	collector := trial.collector(calls)
	before, err := s.collectSourceWitness(ctx, dir, trial, original, collector, len(calls))
	if err != nil || before == nil {
		return nil, err
	}
	after, err := s.collectSourceWitness(ctx, dir, trial, mutated, collector, len(calls))
	if err != nil || after == nil {
		return nil, err
	}
	verified, err := firstVerifiedSourceWitness(calls, before, after, func(witness SourceWitness) (*SourceWitness, error) {
		return s.verifySourceWitness(ctx, dir, trial, original, mutated, witness)
	})
	if err != nil {
		return nil, err
	}
	if verified == nil {
		return nil, ctx.Err()
	}
	if err := s.formatSourceWitnessForTarget(ctx, dir, verified, trial, job.edit.File, original, mutated); err != nil {
		return nil, err
	}
	return verified, nil
}

// firstVerifiedSourceWitness verifies differing calls in order. A call that
// differs but fails verification (NaN, nondeterminism, literal spelling) does
// not end the search; only an error does, or exhausting the attempt budget.
func firstVerifiedSourceWitness(calls, before, after []string, verify func(SourceWitness) (*SourceWitness, error)) (*SourceWitness, error) {
	attempts := 0
	for i, call := range calls {
		if before[i] == after[i] || !sourceWitnessLiteral(before[i]) || !sourceWitnessLiteral(after[i]) {
			continue
		}
		verified, err := verify(SourceWitness{Call: call, Original: before[i], Mutated: after[i]})
		if err != nil {
			return nil, err
		}
		if verified != nil {
			return verified, nil
		}
		attempts++
		if attempts >= maxSourceWitnessVerifications {
			break
		}
	}
	return nil, nil
}

// maxSourceWitnessVerifications bounds how many differing calls are verified
// before giving up, since each verification builds and runs twice.
const maxSourceWitnessVerifications = 4

// formatSourceWitnessForTarget rewrites a verified witness for the external
// test package when that is where tests live. The rewritten file is built and
// run there against the original and the mutant; if it does not pass and fail
// respectively, the internal (already verified) form is kept.
func (s *session) formatSourceWitnessForTarget(ctx context.Context, dir string, witness *SourceWitness, trial sourceWitnessTrial, sourceFile string, original, mutated target.Replacement) error {
	baseName := strings.TrimSuffix(filepath.Base(sourceFile), ".go")
	witness.SuggestedFile = s.rel(filepath.Join(trial.pkg.Dir, baseName+"_witness_test.go"))
	fnName, _, hasParen := strings.Cut(witness.Call, "(")
	if !hasParen || !ast.IsExported(fnName) {
		return nil
	}
	extPkg, ok := s.externalWitnessTarget(sourceFile)
	if !ok || extPkg.Path == trial.pkg.Path || trial.pkg.Name == "main" {
		return nil
	}
	pkgName := extPkg.Name
	if pkgName == "" {
		pkgName = filepath.Base(extPkg.Dir)
	}
	qualifiedCall := trial.pkg.Name + "." + witness.Call
	testingImport := "\t\"testing\"\n"
	testingType := "testing.T"
	if trial.pkg.Name == "testing" {
		testingImport = "\ttmtWitnessTesting \"testing\"\n"
		testingType = "tmtWitnessTesting.T"
	}
	param, gotVar := "t", "got"
	if trial.pkg.Name == "t" || witnessUsesIdent(qualifiedCall, "t") {
		param = "tmtT"
	}
	if trial.pkg.Name == "got" || witnessUsesIdent(qualifiedCall, "got") {
		gotVar = "tmtGot"
	}
	var body strings.Builder
	if trial.buildConstraint != "" {
		body.WriteString(trial.buildConstraint)
	}
	pkgImport := fmt.Sprintf("\t%q\n", trial.pkg.Path)
	if path.Base(trial.pkg.Path) != trial.pkg.Name {
		pkgImport = fmt.Sprintf("\t%s %q\n", trial.pkg.Name, trial.pkg.Path)
	}
	fmt.Fprintf(&body, "package %s\n\nimport (\n%s\n%s)\n\n", pkgName, testingImport, pkgImport)
	fmt.Fprintf(&body, "func %s(%s *%s) {\n\tif %s := %s; %s != %s {\n\t\t%s.Fatalf(%q, %s)\n\t}\n}\n",
		trial.test, param, testingType, gotVar, qualifiedCall, gotVar, witness.Original, param, "got %v, want "+strings.ReplaceAll(witness.Original, "%", "%%"), gotVar)
	formatted, err := format.Source([]byte(body.String()))
	if err != nil {
		return nil
	}
	external := trial
	external.pkg = extPkg
	external.file = filepath.Join(extPkg.Dir, filepath.Base(trial.file))
	if _, err := os.Lstat(external.file); !os.IsNotExist(err) {
		return nil
	}
	base, _, err := s.runSourceWitness(ctx, dir, external, original, string(formatted))
	if err != nil {
		return err
	}
	if !sourceWitnessEvent(base, trial.test, "passed", "pass") {
		return nil
	}
	changed, _, err := s.runSourceWitness(ctx, dir, external, mutated, string(formatted))
	if err != nil {
		return err
	}
	if !sourceWitnessEvent(changed, trial.test, "failed", "fail") {
		return nil
	}
	witness.Call = qualifiedCall
	witness.Code = string(formatted)
	witness.SuggestedFile = s.rel(filepath.Join(extPkg.Dir, baseName+"_witness_test.go"))
	return nil
}

func (s *session) collectSourceWitness(ctx context.Context, dir string, trial sourceWitnessTrial, src target.Replacement, collector string, count int) ([]string, error) {
	run, data, err := s.runSourceWitness(ctx, dir, trial, src, collector)
	if err != nil || !sourceWitnessEvent(run, trial.test, "passed", "pass") {
		return nil, err
	}
	var values []string
	if json.Unmarshal(data, &values) != nil || len(values) != count {
		return nil, nil
	}
	return values, nil
}

func (s *session) verifySourceWitness(ctx context.Context, dir string, trial sourceWitnessTrial, original, mutated target.Replacement, witness SourceWitness) (*SourceWitness, error) {
	assertion := trial.assertion(witness, true)
	base, data, err := s.runSourceWitness(ctx, dir, trial, original, assertion)
	if err != nil || len(data) != 0 || !sourceWitnessEvent(base, trial.test, "passed", "pass") {
		return nil, err
	}
	changed, data, err := s.runSourceWitness(ctx, dir, trial, mutated, assertion)
	if err != nil || !bytes.Equal(data, []byte(trial.marker+"\n"+witness.Mutated)) ||
		!sourceWitnessEvent(changed, trial.test, "failed", "fail") {
		return nil, err
	}
	code, err := format.Source([]byte(trial.assertion(witness, false)))
	if err != nil {
		return nil, err
	}
	witness.Code = string(code)
	witness.Verified = true
	return &witness, nil
}

func sourceWitnessEvent(run commandResult, test, kind, event string) bool {
	return run.kind == kind && slices.Equal(run.tests, []string{test}) &&
		slices.Equal(run.events, []string{"run:" + test, event + ":" + test})
}

func (s *session) runSourceWitness(ctx context.Context, dir string, trial sourceWitnessTrial, src target.Replacement, generated string) (commandResult, []byte, error) {
	if err := ctx.Err(); err != nil {
		return commandResult{}, nil, err
	}
	runDir, err := os.MkdirTemp(dir, "trial-")
	if err != nil {
		return commandResult{}, nil, err
	}
	defer os.RemoveAll(runDir)
	overlay, err := makeOverlay(runDir, []target.Replacement{src, {Path: trial.file, Data: []byte(generated), Synthetic: true}})
	if err != nil {
		return commandResult{}, nil, err
	}
	execDir, err := os.MkdirTemp(runDir, "cwd-")
	if err != nil {
		return commandResult{}, nil, err
	}
	bin := consumer{pkg: trial.pkg.Path, dir: execDir, binary: filepath.Join(runDir, "witness.test")}
	if err := s.build(ctx, overlay, &bin, 1); err != nil {
		// A source candidate or the additional test may be unbuildable.
		return commandResult{}, nil, ctx.Err()
	}
	output := filepath.Join(runDir, "observed")
	env := testEnv("PATH="+filepath.Join(s.env.GOROOT, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		sourceWitnessEnvironment+"="+output)
	command := s.recordTestResult(runCommandIsolated(ctx, s.cfg.Timeout, s.killGrace(), s.cfg.Network == "none", execDir, env, bin.binary,
		"-test.v=test2json", "-test.timeout="+s.cfg.Timeout.String(), "-test.run=^"+trial.test+"$"))
	if err := ctx.Err(); err != nil {
		return command, nil, err
	}
	data, err := readSourceWitnessOutput(output)
	return command, data, err
}

func (trial sourceWitnessTrial) expectedExpr(original string) string {
	if trial.idents.hasBool {
		switch original {
		case "true":
			return "(0 == 0)"
		case "false":
			return "(0 != 0)"
		}
	}
	return original
}

func readSourceWitnessOutput(path string) ([]byte, error) {
	const limit = 128 * 1024
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if len(data) > limit {
		return nil, nil
	}
	return data, err
}

func (trial sourceWitnessTrial) collector(calls []string) string {
	var body strings.Builder
	param := "tmt" + trial.test + "T"
	fmt.Fprintf(&body, "package %s\n", trial.pkg.Name)
	body.WriteString(`import (
	tmtWitnessJSON "encoding/json"
	tmtWitnessMath "math"
	tmtWitnessOS "os"
	tmtWitnessReflect "reflect"
	tmtWitnessStrconv "strconv"
	tmtWitnessTesting "testing"
)
`)
	fmt.Fprintf(&body, "func %s(%s *tmtWitnessTesting.T) {\n", trial.test, param)
	fmt.Fprintf(&body, `tmtCapture := func(tmtCall func() interface{}) (tmtResult string) {
	defer func() { _ = recover() }()
	return %s(tmtCall())
}
`, trial.literalName())
	body.WriteString("tmtValues := []string{\n")
	for _, call := range calls {
		fmt.Fprintf(&body, "tmtCapture(func() interface{} { return %s }),\n", call)
	}
	fmt.Fprintf(&body, `}
tmtData, tmtErr := tmtWitnessJSON.Marshal(tmtValues)
if tmtErr != nil { %s.Fatal(tmtErr) }
if tmtErr := tmtWitnessOS.WriteFile(tmtWitnessOS.Getenv(%q), tmtData, 0600); tmtErr != nil { %s.Fatal(tmtErr) }
}
`, param, sourceWitnessEnvironment, param)
	body.WriteString(trial.literalFunction())
	return body.String()
}

func (trial sourceWitnessTrial) assertion(witness SourceWitness, proof bool) string {
	var body strings.Builder
	if !proof && trial.buildConstraint != "" {
		body.WriteString(trial.buildConstraint)
	}
	fmt.Fprintf(&body, "package %s\n", trial.pkg.Name)
	expected := trial.expectedExpr(witness.Original)
	if proof {
		param := "tmt" + trial.test + "T"
		gotVar := "tmt" + trial.test + "Got"
		body.WriteString(`import (
	tmtWitnessMath "math"
	tmtWitnessOS "os"
	tmtWitnessReflect "reflect"
	tmtWitnessStrconv "strconv"
	tmtWitnessTesting "testing"
)
`)
		fmt.Fprintf(&body, "func %s(%s *tmtWitnessTesting.T) {\nif %s := %s; %s != %s {\n",
			trial.test, param, gotVar, witness.Call, gotVar, expected)
		fmt.Fprintf(&body, "if tmtErr := tmtWitnessOS.WriteFile(tmtWitnessOS.Getenv(%q), []byte(%q+%s(%s)), 0600); tmtErr != nil { %s.Fatal(tmtErr) }\n",
			sourceWitnessEnvironment, trial.marker+"\n", trial.literalName(), gotVar, param)
		fmt.Fprintf(&body, "%s.Fatalf(%q, %s)\n}\n}\n", param, "got %v, want "+strings.ReplaceAll(witness.Original, "%", "%%"), gotVar)
		body.WriteString(trial.literalFunction())
		return body.String()
	}
	testingType, param, gotVar := "testing.T", "t", "got"
	if trial.idents.hasTesting {
		body.WriteString("import tmtWitnessTesting \"testing\"\n")
		testingType = "tmtWitnessTesting.T"
	} else {
		body.WriteString("import \"testing\"\n")
	}
	if trial.idents.hasT || witnessUsesIdent(witness.Call, "t") {
		param = "tmtT"
		if witnessUsesIdent(witness.Call, param) {
			param = "tmt" + trial.test + "T"
		}
	}
	if trial.idents.hasGot || witnessUsesIdent(witness.Call, "got") {
		gotVar = "tmtGot"
		if witnessUsesIdent(witness.Call, gotVar) {
			gotVar = "tmt" + trial.test + "Got"
		}
	}
	fmt.Fprintf(&body, "func %s(%s *%s) {\nif %s := %s; %s != %s {\n", trial.test, param, testingType, gotVar, witness.Call, gotVar, expected)
	fmt.Fprintf(&body, "%s.Fatalf(%q, %s)\n}\n}\n", param, "got %v, want "+strings.ReplaceAll(witness.Original, "%", "%%"), gotVar)
	return body.String()
}

func (trial sourceWitnessTrial) literalName() string {
	return "tmt" + trial.test + "Literal"
}

func (trial sourceWitnessTrial) literalFunction() string {
	return "func " + trial.literalName() + `(value interface{}) string {
	v := tmtWitnessReflect.ValueOf(value)
	switch v.Kind() {
	case tmtWitnessReflect.Bool:
		return tmtWitnessStrconv.FormatBool(v.Bool())
	case tmtWitnessReflect.String:
		if len(v.String()) <= 128 { return tmtWitnessStrconv.Quote(v.String()) }
	case tmtWitnessReflect.Int, tmtWitnessReflect.Int8, tmtWitnessReflect.Int16, tmtWitnessReflect.Int32, tmtWitnessReflect.Int64:
		return tmtWitnessStrconv.FormatInt(v.Int(), 10)
	case tmtWitnessReflect.Uint, tmtWitnessReflect.Uint8, tmtWitnessReflect.Uint16, tmtWitnessReflect.Uint32, tmtWitnessReflect.Uint64, tmtWitnessReflect.Uintptr:
		return tmtWitnessStrconv.FormatUint(v.Uint(), 10)
	case tmtWitnessReflect.Float32, tmtWitnessReflect.Float64:
		f := v.Float()
		if f == 0 { return "0" }
		if !tmtWitnessMath.IsNaN(f) && !tmtWitnessMath.IsInf(f, 0) {
			return tmtWitnessStrconv.FormatFloat(f, 'g', -1, v.Type().Bits())
		}
	}
	return ""
}
`
}

// MergeSourceWitnessFiles combines verified SourceWitness snippets targeting the
// same SuggestedFile into a single compilable Go test file per destination.
func MergeSourceWitnessFiles(findings []Finding) []WitnessFile {
	type fileGroup struct {
		file    string
		entries []*SourceWitness
	}
	byFile := make(map[string]*fileGroup)
	var order []string
	for i := range findings {
		w := findings[i].SourceWitness
		if w == nil || !w.Verified || w.Code == "" || w.SuggestedFile == "" {
			continue
		}
		g, ok := byFile[w.SuggestedFile]
		if !ok {
			g = &fileGroup{file: w.SuggestedFile}
			byFile[w.SuggestedFile] = g
			order = append(order, w.SuggestedFile)
		}
		g.entries = append(g.entries, w)
	}
	if len(order) == 0 {
		return nil
	}
	out := make([]WitnessFile, 0, len(order))
	for _, file := range order {
		g := byFile[file]
		merged := mergeGoWitnessSnippets(file, g.entries)
		out = append(out, merged...)
	}
	return out
}

func importLocalName(alias, quotedPath string) string {
	if alias != "" {
		return alias
	}
	unquoted, err := strconv.Unquote(quotedPath)
	if err != nil {
		unquoted = strings.Trim(quotedPath, `"`)
	}
	return path.Base(unquoted)
}

func mergeGoWitnessSnippets(baseFile string, entries []*SourceWitness) []WitnessFile {
	type checkKey struct{ call, original, imports string }
	seenChecks := make(map[checkKey]bool)
	var unique []*SourceWitness
	for _, w := range entries {
		var impPaths []string
		fset := token.NewFileSet()
		if parsed, err := parser.ParseFile(fset, "", w.Code, 0); err == nil {
			for _, imp := range parsed.Imports {
				impPaths = append(impPaths, imp.Path.Value)
			}
			slices.Sort(impPaths)
		}
		key := checkKey{call: w.Call, original: w.Original, imports: strings.Join(impPaths, ",")}
		if key.call != "" && seenChecks[key] {
			continue
		}
		seenChecks[key] = true
		unique = append(unique, w)
	}
	if len(unique) == 0 {
		return nil
	}
	if len(unique) == 1 {
		return []WitnessFile{{File: baseFile, Code: unique[0].Code}}
	}
	type importKey struct{ alias, path string }
	type fileBucket struct {
		buildTag    string
		pkgName     string
		seenImports map[importKey]bool
		localNames  map[string]string // localName -> quotedPath
		imports     []importKey
		seenFuncs   map[string]bool
		funcs       []string
	}
	var buckets []*fileBucket
	for _, w := range unique {
		buildTag := extractGoBuildHeader(w.Code)
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, "", w.Code, 0)
		if err != nil {
			continue
		}
		var target *fileBucket
		for _, b := range buckets {
			if b.pkgName != parsed.Name.Name || b.buildTag != buildTag {
				continue
			}
			conflict := false
			for _, imp := range parsed.Imports {
				alias := ""
				if imp.Name != nil {
					alias = imp.Name.Name
				}
				local := importLocalName(alias, imp.Path.Value)
				if existingPath, exists := b.localNames[local]; exists && existingPath != imp.Path.Value {
					conflict = true
					break
				}
			}
			if !conflict {
				target = b
				break
			}
		}
		if target == nil {
			target = &fileBucket{
				buildTag:    buildTag,
				pkgName:     parsed.Name.Name,
				seenImports: make(map[importKey]bool),
				localNames:  make(map[string]string),
				seenFuncs:   make(map[string]bool),
			}
			buckets = append(buckets, target)
		}
		for _, imp := range parsed.Imports {
			alias := ""
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			key := importKey{alias: alias, path: imp.Path.Value}
			if !target.seenImports[key] {
				target.seenImports[key] = true
				target.imports = append(target.imports, key)
				target.localNames[importLocalName(alias, imp.Path.Value)] = imp.Path.Value
			}
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			origName := fn.Name.Name
			if target.seenFuncs[origName] {
				for suffix := 2; ; suffix++ {
					cand := fmt.Sprintf("%s_%d", origName, suffix)
					if !target.seenFuncs[cand] {
						fn.Name.Name = cand
						break
					}
				}
			}
			target.seenFuncs[fn.Name.Name] = true
			var fnBuf bytes.Buffer
			if err := format.Node(&fnBuf, fset, fn); err == nil {
				target.funcs = append(target.funcs, fnBuf.String())
			}
		}
	}
	var out []WitnessFile
	for idx, target := range buckets {
		if target.pkgName == "" || len(target.funcs) == 0 {
			continue
		}
		slices.SortFunc(target.imports, func(a, b importKey) int {
			if c := strings.Compare(a.path, b.path); c != 0 {
				return c
			}
			return strings.Compare(a.alias, b.alias)
		})
		var b strings.Builder
		if target.buildTag != "" {
			b.WriteString(target.buildTag)
		}
		fmt.Fprintf(&b, "package %s\n\n", target.pkgName)
		if len(target.imports) == 1 {
			if target.imports[0].alias != "" {
				fmt.Fprintf(&b, "import %s %s\n\n", target.imports[0].alias, target.imports[0].path)
			} else {
				fmt.Fprintf(&b, "import %s\n\n", target.imports[0].path)
			}
		} else if len(target.imports) > 1 {
			b.WriteString("import (\n")
			for _, imp := range target.imports {
				if imp.alias != "" {
					fmt.Fprintf(&b, "\t%s %s\n", imp.alias, imp.path)
				} else {
					fmt.Fprintf(&b, "\t%s\n", imp.path)
				}
			}
			b.WriteString(")\n\n")
		}
		for i, fn := range target.funcs {
			if i > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(fn)
		}
		b.WriteByte('\n')
		code := b.String()
		if formatted, err := format.Source([]byte(code)); err == nil {
			code = string(formatted)
		}
		dest := baseFile
		if idx > 0 {
			dest = strings.TrimSuffix(baseFile, "_test.go") + fmt.Sprintf("_%d_test.go", idx+1)
		}
		out = append(out, WitnessFile{File: dest, Code: code})
	}
	return out
}

var knownGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true, "freebsd": true,
	"hurd": true, "illumos": true, "ios": true, "js": true, "linux": true,
	"nacl": true, "netbsd": true, "openbsd": true, "plan9": true, "solaris": true,
	"wasip1": true, "windows": true, "zos": true,
}

var knownGOARCH = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true, "arm64": true,
	"arm64be": true, "armbe": true, "loong64": true, "mips": true, "mips64": true,
	"mips64le": true, "mips64p32": true, "mips64p32le": true, "mipsle": true,
	"ppc": true, "ppc64": true, "ppc64le": true, "riscv": true, "riscv64": true,
	"s390": true, "s390x": true, "sparc": true, "sparc64": true, "wasm": true,
}

func sourceBuildConstraint(sourceFile string, source []byte) string {
	var expr constraint.Expr
	var plusExpr constraint.Expr
	fset := token.NewFileSet()
	if parsed, err := parser.ParseFile(fset, sourceFile, source, parser.ParseComments|parser.PackageClauseOnly); err == nil {
		for _, cg := range parsed.Comments {
			if cg.Pos() >= parsed.Package {
				break
			}
			for _, c := range cg.List {
				// Only single-line // comments are valid Go build constraints; ignore /* ... */ block comments.
				if !strings.HasPrefix(c.Text, "//") {
					continue
				}
				trimmed := strings.TrimSpace(c.Text)
				if constraint.IsGoBuild(trimmed) {
					if p, err := constraint.Parse(trimmed); err == nil {
						expr = p
					}
					break
				}
				if constraint.IsPlusBuild(trimmed) {
					if p, err := constraint.Parse(trimmed); err == nil {
						if plusExpr == nil {
							plusExpr = p
						} else {
							plusExpr = &constraint.AndExpr{X: plusExpr, Y: p}
						}
					}
				}
			}
			if expr != nil {
				break
			}
		}
	}
	if expr == nil {
		expr = plusExpr
	}
	stem := strings.TrimSuffix(filepath.Base(sourceFile), ".go")
	stem = strings.TrimSuffix(stem, "_test")
	parts := strings.Split(stem, "_")
	var fileTags []string
	if len(parts) >= 3 && knownGOOS[parts[len(parts)-2]] && knownGOARCH[parts[len(parts)-1]] {
		fileTags = append(fileTags, parts[len(parts)-2], parts[len(parts)-1])
	} else if len(parts) >= 2 && (knownGOOS[parts[len(parts)-1]] || knownGOARCH[parts[len(parts)-1]]) {
		fileTags = append(fileTags, parts[len(parts)-1])
	}
	for _, tag := range fileTags {
		tagExpr := &constraint.TagExpr{Tag: tag}
		if expr == nil {
			expr = tagExpr
		} else {
			expr = &constraint.AndExpr{X: expr, Y: tagExpr}
		}
	}
	if expr == nil {
		return ""
	}
	return "//go:build " + expr.String() + "\n\n"
}

func extractGoBuildHeader(code string) string {
	for line := range strings.SplitSeq(code, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "package ") {
			break
		}
		if constraint.IsGoBuild(trimmed) {
			return trimmed + "\n\n"
		}
	}
	return ""
}
