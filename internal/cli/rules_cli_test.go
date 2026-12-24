package cli

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestListRulesNeedsNoProject(t *testing.T) {
	code, out, errOut := runCLI("analyze", "--dir", t.TempDir(), "--list-rules")
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	profile, added, ok := strings.Cut(out, "Added by --full and --source-only:")
	if !ok {
		t.Fatalf("no sections:\n%s", out)
	}
	names := func(text string) (names []string) {
		for line := range strings.Lines(text) {
			if fields := strings.Fields(line); strings.HasPrefix(line, "  ") {
				names = append(names, fields[0])
			}
		}
		return names
	}
	for _, rule := range []string{"boundary", "source-operator", "boolean-operand", "min-max", "guard-outcome", "return-nil"} {
		if !slices.Contains(names(profile), rule) || slices.Contains(names(added), rule) {
			t.Errorf("%s has to be in the default profile only:\n%s", rule, out)
		}
	}
	if !slices.Contains(names(added), "string-literal") || !strings.Contains(out, "[categories: arithmetic, bitwise, comparison, logical]") {
		t.Errorf("incomplete list:\n%s", out)
	}
	if _, help, _ := runCLI("--help"); !strings.Contains(help, "--list-rules") || !strings.Contains(help, "--rule") {
		t.Errorf("--help does not lead to the rules:\n%s", help)
	}
}

func rulesFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":        "module example.org/rules\n\ngo 1.26.0\n",
		"rules.go":      "package rules\n\nfunc In(x int, on bool) bool { return on && x > 3 }\n",
		"rules_test.go": "package rules\n\nimport \"testing\"\n\nfunc TestIn(t *testing.T) {\n\tif !In(9, true) {\n\t\tt.Fatal(\"in\")\n\t}\n}\n",
	})
	return dir
}

func TestRuleOptions(t *testing.T) {
	dir := rulesFixture(t)
	listed := func(args ...string) []string {
		t.Helper()
		report, code := analyzeJSON(t, dir, append([]string{"--list"}, args...)...)
		if code != 0 {
			t.Fatalf("%q: exit %d", args, code)
		}
		var rules []string
		for _, f := range report.Findings {
			rules = append(rules, f.Rule)
		}
		slices.Sort(rules)
		return slices.Compact(rules)
	}
	if got := listed("--rule", "boolean-operand", "--rule=boundary"); !slices.Equal(got, []string{"boolean-operand", "boundary"}) {
		t.Errorf("--rule selects %q", got)
	}
	writeFiles(t, dir, map[string]string{"tmt.toml": "[go]\nrules = [\"boundary\", \"negation\"]\nexclude_rules = [\"negation\"]\n"})
	if got := listed(); !slices.Equal(got, []string{"boundary"}) {
		t.Errorf("tmt.toml selects %q", got)
	}
	if got := listed("--rule", "source-operator:logical"); !slices.Equal(got, []string{"source-operator"}) {
		t.Errorf("--rule does not replace the rules of tmt.toml: %q", got)
	}
	for arg, want := range map[string]string{"min-mx": `did you mean "min-max"`, "string-literal": "needs --full or --source-only"} {
		if code, _, errOut := runCLI("analyze", "--dir", dir, "--no-config", "--rule", arg); code != 1 || !strings.Contains(errOut, want) {
			t.Errorf("--rule %s: exit %d, %s", arg, code, errOut)
		}
	}
}

// A baseline of --full survives a rewrite by the default profile, except for
// entries that the profile evaluates and no longer finds.
func TestDefaultProfileRewritesBaseline(t *testing.T) {
	dir := rulesFixture(t)
	path := dir + "/baseline.json"
	if code, _, errOut := runCLI("baseline", "--dir", dir, "--no-config", "--full", "--out", path); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if report, code := analyzeJSON(t, dir, "--no-config", "--baseline", path, "--rule", "boolean-operand", "--rule", "source-operator"); code != 0 || report.Suppressed == 0 {
		t.Errorf("the default profile does not find the IDs of --full: exit %d, %+v", code, report)
	}
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	before := read()
	if !strings.Contains(before, "integer-step") {
		t.Fatalf("the fixture has no entry outside the default profile: %s", before)
	}
	writeFiles(t, dir, map[string]string{"rules_test.go": "package rules\n\nimport \"testing\"\n\nfunc TestIn(t *testing.T) {\n\tif !In(9, true) || In(9, false) || In(1, true) {\n\t\tt.Fatal(\"in\")\n\t}\n}\n"})
	if code, _, errOut := runCLI("baseline", "--dir", dir, "--no-config", "--out", path); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	after := read()
	if strings.Contains(after, "boolean-operand") || !strings.Contains(after, "integer-step") {
		t.Errorf("baseline after the rewrite: %s", after)
	}
}
