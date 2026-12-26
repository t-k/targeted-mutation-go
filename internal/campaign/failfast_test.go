package campaign

import (
	"bytes"
	"strings"
	"testing"
)

func TestFailfastInventory(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/ff\n\ngo 1.26.0\n")
	fixture(t, dir, "rule.go", `package ff
func Allow(n int) bool { return n > 0 }
`)
	fixture(t, dir, "rule_test.go", `package ff
import "testing"
func TestSuite(t *testing.T) {
 _ = Allow(1) // Leave the boundary at zero untested.
 ran := false
 testing.RunTests(func(string,string)(bool,error){return true,nil}, []testing.InternalTest{
 {Name: "expected", F: func(t *testing.T) { t.Fail() }},
 {Name: "has space", F: func(t *testing.T) { ran = true }},
 })
 if !ran { t.Fatal("missing second test") }
}
`)
	for _, mode := range []string{"default", "full", "source", "audit"} {
		t.Run(mode, func(t *testing.T) {
			cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 1, Full: mode == "full", SourceOnly: mode == "source"}
			if mode == "audit" {
				cfg.Audit = 1
			}
			r, err := Run(t.Context(), cfg)
			var survived bool
			for _, f := range r.Findings {
				switch f.Status {
				case "input-gap", "assertion-gap", "source-survivor":
					survived = true
				case "unstable", "audit-disagreement":
					t.Errorf("unexpected verdict %+v", f)
				}
			}
			if err != nil || !survived || r.Survived == 0 || r.Killed != 0 || r.Incomplete != 0 || mode == "audit" && r.Audited != 1 {
				t.Fatalf("err=%v survived=%d killed=%d incomplete=%d audited=%d findings=%+v", err, r.Survived, r.Killed, r.Incomplete, r.Audited, r.Findings)
			}
		})
	}
}

func TestPriorAndIndirectFailfast(t *testing.T) {
	for _, prior := range []bool{true, false} {
		dir := t.TempDir()
		fixture(t, dir, "go.mod", "module example.org/ff\n\ngo 1.26.0\n")
		fixture(t, dir, "rule.go", "package ff\nfunc Allow(n int) bool {return n>0}\n")
		fixture(t, dir, "helper/helper.go", `package helper
import "testing"
func Check(t *testing.T) {
 ran:=false
 testing.RunTests(func(string,string)(bool,error){return true,nil},[]testing.InternalTest{
 {Name:"expected",F:func(t *testing.T){t.Fail()}},
 {Name:"next",F:func(t *testing.T){ran=true}},
 })
 if !ran {t.Fatal("missing second test")}
}`)
		fixture(t, dir, "rule_test.go", `package ff
import ("testing"; "example.org/ff/helper")
func TestSuite(t *testing.T){ _=Allow(1); helper.Check(t) }
`)
		cfg := Config{Dir: dir, Patterns: []string{"."}, Jobs: 1}
		if prior {
			commitPRBase(t, dir)
			cfg.Since = "HEAD"
			fixture(t, dir, "rule_test.go", "package ff\nimport \"testing\"\nfunc TestSuite(t *testing.T){_=Allow(1)}\n")
		}
		for _, source := range []bool{true, false} {
			cfg.SourceOnly = source
			r, err := Run(t.Context(), cfg)
			if err != nil || r.Incomplete != 0 || prior && (r.WeakenedChecks == nil || r.WeakenedChecks.Evaluated == 0 || r.WeakenedChecks.Weakened != 0) || !prior && (r.Survived == 0 || r.Killed != 0) {
				t.Errorf("prior=%v source=%v err=%v checks=%+v findings=%+v", prior, source, err, r.WeakenedChecks, r.Findings)
			}
		}
	}
}

func TestEarlyAuditWarning(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/early\n\ngo 1.26.0\n")
	fixture(t, dir, "rule.go", "package early\n")
	var w bytes.Buffer
	_, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"."}, Audit: 2, Warn: &w})
	if err != nil || strings.Count(w.String(), "note: --audit 2 matched 0 auditable candidate(s)") != 1 {
		t.Fatal(err, w.String())
	}
}
