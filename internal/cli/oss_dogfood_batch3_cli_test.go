package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

// F-08: --skip-test and skip_test reach the campaign, for analyze and baseline.
func TestBatch3SkipTestFlagAndConfig(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/skip\n\ngo 1.26.0\n", "limit.go": "package skip\n\nfunc Limit(n int) bool { return n >= 10 }\n",
		"limit_test.go": `package skip

import "testing"

func TestLimit(t *testing.T) {
	if !Limit(10) || Limit(9) || !Limit(11) {
		t.Fatal("limit")
	}
}

func TestFlaky(t *testing.T) { t.Fatal("always fails") }
`})
	execute := func(args ...string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := Execute(context.Background(), append(args, "."), &stdout, &stderr)
		return code, stdout.String() + stderr.String()
	}
	if code, out := execute("analyze", "--dir", dir); code != 1 || !strings.Contains(out, "TestFlaky") {
		t.Fatalf("exit %d without --skip-test:\n%s", code, out)
	}
	if code, out := execute("analyze", "--dir", dir, "--skip-test", "^TestFlaky$"); code != 0 {
		t.Errorf("exit %d with --skip-test:\n%s", code, out)
	}
	if code, out := execute("baseline", "--dir", dir, "--skip-test", "^TestFlaky$", "--out", filepath.Join(t.TempDir(), "baseline.json")); code != 0 {
		t.Errorf("exit %d for baseline:\n%s", code, out)
	}
	if code, out := execute("analyze", "--dir", dir, "--skip-test", "Test("); code != 1 || !strings.Contains(out, `invalid --skip-test "Test("`) {
		t.Errorf("exit %d for an invalid expression:\n%s", code, out)
	}

	writeFiles(t, dir, map[string]string{".tmt.toml": "[analyze]\nskip_test = \"^TestFlaky$\"\n"})
	if code, out := execute("analyze", "--dir", dir); code != 0 {
		t.Errorf("exit %d with skip_test:\n%s", code, out)
	}
	if code, out := execute("analyze", "--dir", dir, "--skip-test", "^TestOther$"); code != 1 || !strings.Contains(out, "TestFlaky") {
		t.Errorf("exit %d when the flag overrides skip_test:\n%s", code, out)
	}
	writeFiles(t, dir, map[string]string{".tmt.toml": "[analyze]\nskip_test = \"Test[\"\n"})
	if code, out := execute("analyze", "--dir", dir); code != 1 || !strings.Contains(out, "invalid --skip-test") {
		t.Errorf("exit %d for an invalid skip_test:\n%s", code, out)
	}
}

// F-17: the stubs carry the inputs the report already knows.
func TestBatch3TodosContainInputHints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "todo_test.go")
	report := campaign.Report{Findings: []campaign.Finding{
		{ID: "a", Status: "input-gap", File: "a.go", Line: 1, Interval: []string{"4801", "5000"},
			Witness: &campaign.Witness{Input: "4999", Operand: "price", Original: false, Mutant: true, Call: "Free(4999)"}},
		{ID: "b", Status: "input-gap", File: "a.go", Line: 2, Interval: []string{"1", "2"}, DisplayInterval: []string{"1ns", "2ns"},
			Witness: &campaign.Witness{Input: "512", Operand: "len(c)", Original: true}, Detail: "witness not synthesized: methods are not supported"},
		{ID: "c", Status: "input-gap", File: "a.go", Line: 3, Detail: "distinguishing margin: a = b - 1; witness not synthesized: x"},
		{ID: "d", Status: "source-survivor", File: "a.go", Line: 4,
			SourceWitness: &campaign.SourceWitness{Call: "F(\"a\nb\")", Original: "1", Mutated: "2", Verified: true}},
	}}
	if written, _, err := emitTodosFile(path, report); err != nil || written != 4 {
		t.Fatalf("wrote %d: %v", written, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"// observed-equivalent thresholds: 4801..5000\n// add a check for Free(4999) == false (mutant: true)\n",
		"// observed-equivalent thresholds: 1ns..2ns\n// distinguishing operand: len(c) = 512 (original: true, mutant: false)\n",
		"// distinguishing margin: a = b - 1\n",
		"// verified with F(",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %q in:\n%s", want, data)
		}
	}
	if strings.Contains(string(data), "not synthesized") {
		t.Errorf("stub repeats a tool diagnostic:\n%s", data)
	}
}

// semver: without --suggest-assertions, the stub of an assertion gap still says
// which input tells the mutant apart, or how to find it.
func TestTodosExplainAssertionGaps(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod": "module example.org/todo\n\ngo 1.26.0\n",
		"limit.go": `package todo

type Box struct{ size int }

func Limit(n int) bool { return n > 5 }

func (b Box) Full() bool { return b.size > 7 }

func Less(a, b int) bool { return a < b }
`,
		"limit_test.go": `package todo

import "testing"

func TestLimit(t *testing.T) {
	if Limit(5) || !Limit(100) {
		t.Fatal("limit")
	}
	_ = Limit(6)
	if (Box{7}).Full() || !(Box{100}).Full() {
		t.Fatal("full")
	}
	_ = Box{8}.Full()
	if !Less(1, 2) || Less(2, 1) {
		t.Fatal("less")
	}
	_ = Less(3, 3)
}
`})
	run := func(name string, args ...string) (string, string) {
		path := filepath.Join(t.TempDir(), name+"_test.go")
		var stdout, stderr bytes.Buffer
		code := Execute(context.Background(), append([]string{"analyze", "--dir", dir, "--format", "json", "--emit-todos", path}, append(args, ".")...), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("exit %d:\n%s%s", code, &stdout, &stderr)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data), stdout.String()
	}
	checkpoint := filepath.Join(t.TempDir(), "run.jsonl")
	for _, pass := range []string{"first run", "resumed run"} {
		todos, report := run("plain", "--checkpoint", checkpoint)
		for _, want := range []string{
			"// ASSERTION GAP at limit.go:5",
			"// add a check for Limit(6) == true (mutant: false)\n// a test already uses this input; pass --suggest-assertions to find it\n",
			"// distinguishing operand: b.size = 8 (original: true, mutant: false)\n// a test already uses this input; pass --suggest-assertions to find it\n",
			"// pass --suggest-assertions to find the distinguishing input and the tests that use it\n",
		} {
			if !strings.Contains(todos, want) {
				t.Errorf("%s: missing %q in:\n%s", pass, want, todos)
			}
		}
		if strings.Contains(report, `"input": "6"`) || strings.Contains(report, "Observed") {
			t.Errorf("%s: the JSON report changed:\n%s", pass, report)
		}
	}
	if todos, _ := run("suggested", "--suggest-assertions"); strings.Contains(todos, "pass --suggest-assertions") || !strings.Contains(todos, "source tests: TestLimit") {
		t.Errorf("--suggest-assertions already answers the hint:\n%s", todos)
	}
}
