package campaign

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

// Coverage ledger
// ## 対象ファイル
// isolation.go checks production, internal and external tests. parallel_recheck.go
// adds proof-based settlement to the existing serial/checkpoint tests.
// ## PICT
// 必須の組み合わせ: perf-isolation.seed.tsv
// Verdict, package proof, collision history, crash attribution and subprocess use.
// ## TLA+
// Isolation checks that a successful control alone cannot justify settlement.
func TestIsolation(t *testing.T) {
	for name, body := range map[string]string{
		"floating":  "//go:linkname f g\n\nfunc f(){}",
		"generic":   "func f[M ~map[int]int](m M){for range m{}}",
		"port":      `import "net"; func f(){net.Listen("tcp", ":8080")}`,
		"ready":     `var ready bool; func f(){ready=true}`,
		"address":   `var n int; func f(){_=&n}`,
		"inc":       `var n int; func f(){n++}`,
		"map":       `var m=map[int]int{}; func f(){m[0]=1}`,
		"once":      `import "sync"; func f(){var o sync.Once; o.Do(func(){})}`,
		"env":       `import "os"; func f(){os.Setenv("k","v")}`,
		"go":        `func f(){go func(){}()}`,
		"clock":     `import "time"; func f(){time.Now()}`,
		"unsafe":    `import "unsafe"; type P unsafe.Pointer`,
		"init":      `func init(){}`,
		"main":      `import "testing"; func TestMain(m *testing.M){}`,
		"alias":     `import "testing"; func f(t *testing.T){g:=t.Setenv; g("a","b")}`,
		"interface": `import "testing"; func f(t *testing.T){var x interface{Parallel()}=t; x.Parallel()}`,
		"type":      `func f(){missing()}`,
		"external":  `import _ "example.org/unverified"`,
		"setenv":    `import "testing"; func TestX(t *testing.T){t.Setenv("a","b")}`,
		"chdir":     `import "testing"; func TestX(t *testing.T){t.Chdir(".")}`,
		"temp":      `import "testing"; func TestX(t *testing.T){t.TempDir()}`,
		"parallel":  `import "testing"; func TestX(t *testing.T){t.Parallel()}`,
		"pure":      `import "testing"; func TestX(t *testing.T){if 1!=1 {t.Fatal("bad")}}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, file := range []string{"p.go", "p_test.go", "ext_test.go"} {
				pkg := "p"
				if file == "ext_test.go" {
					pkg = "p_test"
				}
				if err := os.WriteFile(filepath.Join(dir, file), []byte("package "+pkg+"\n"+body), 0600); err != nil {
					t.Fatal(err)
				}
				if got := analyzePackageIsolation([]target.Package{{Path: "p", Dir: dir}})["p"]; got != (name == "pure") {
					t.Fatalf("%s: isolated=%v", file, got)
				}
				if err := os.Remove(filepath.Join(dir, file)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestAnalysisIsolation(t *testing.T) {
	dir := t.TempDir()
	data, err := os.ReadFile("../analysis/analysis.go")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "analysis.go"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if !analyzePackageIsolation([]target.Package{{Path: "analysis", Dir: dir}})["analysis"] {
		t.Fatal("pure analysis rejected")
	}
	s := &session{cfg: Config{Jobs: 2}, collisions: &collisionLog{}, testPackages: []target.Package{{Path: "analysis", Dir: dir}}}
	results := make([]sourceResult, 2)
	results[0].finding = Finding{Status: "killed", Packages: []string{"analysis"}, Tests: []string{"TestPure"}}
	results[0].provisional = true
	results[1].finding.Status = "assertion-gap"
	err = s.recheckParallelResults(t.Context(), 0, results, func(int) recheckJob {
		return recheckJob{rerun: func(*session) sourceResult { t.Fatal("unexpected serial recheck"); return sourceResult{} }}
	})
	if err != nil || results[0].provisional || results[0].finding.Status != "killed" {
		t.Fatalf("settlement: %+v, %v", results[0], err)
	}
	// TestThresholdPICT reads a fixture through os.ReadFile.
	if analyzePackageIsolation([]target.Package{{Path: "analysis", Dir: "../analysis"}})["analysis"] {
		t.Fatal("os import accepted")
	}
}

func TestIsolationGuards(t *testing.T) {
	dir := t.TempDir()
	p := []target.Package{{Path: "p", Dir: dir}}
	for _, name := range []string{"x.go", "x.sx"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("package p"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if analyzePackageIsolation(p)["p"] {
		t.Fatal("accepted assembly")
	}
	s := session{collisions: &collisionLog{}, testPackages: p, testOverlays: []target.Replacement{{}}}
	s.prepareIsolation()
	if s.collisions.isolatedPkgs != nil {
		t.Fatal("analyzed overlay")
	}
	s.collisions.isolatedPkgs = map[string]bool{"p": true}
	var r sourceResult
	r.finding = Finding{Status: "killed", Packages: []string{"p"}}
	if s.isKillIsolated(&r) {
		t.Fatal("accepted overlay")
	}
	s.testOverlays = nil
	r.finding.Detail = crashKillDetail + " resumed"
	if s.isKillIsolated(&r) {
		t.Fatal("accepted crash")
	}
}
