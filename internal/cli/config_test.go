package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

func TestTOMLConfigParsingAndValidation(t *testing.T) {
	cfg, err := parseTOMLConfig(".tmt.toml", `
# project defaults
[analyze]
patterns = ["./internal/..."]
exclude_rules = [
  "negation", # keep boundaries only
  "empty-block",
]
full = true
jobs = 2
timeout = "15s"
build_timeout = '3m'
format = "json"
baseline = ".tmt-baseline.json"
`)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.hasPatterns || len(cfg.Patterns) != 1 || cfg.Patterns[0] != "./internal/..." {
		t.Fatalf("unexpected patterns: %+v", cfg.Patterns)
	}
	if !cfg.hasExcludeRules || len(cfg.ExcludeRules) != 2 || cfg.ExcludeRules[0] != "negation" || cfg.ExcludeRules[1] != "empty-block" {
		t.Fatalf("unexpected exclude_rules: %+v", cfg.ExcludeRules)
	}
	if cfg.Full == nil || !*cfg.Full || cfg.Jobs == nil || *cfg.Jobs != 2 || cfg.Format == nil || *cfg.Format != "json" {
		t.Fatalf("unexpected scalar values: %+v", cfg)
	}
	if cfg.Timeout == nil || cfg.Timeout.String() != "15s" || cfg.BuildTimeout == nil || cfg.BuildTimeout.String() != "3m0s" {
		t.Fatalf("unexpected durations: timeout=%v build=%v", cfg.Timeout, cfg.BuildTimeout)
	}

	for _, tc := range []struct {
		name string
		src  string
		want string
	}{
		{"unknown key", `unknown_flag = true`, "unknown config key"},
		{"duplicate key", "full = true\nfull = false\n", "duplicate config key"},
		{"unknown section", "[other]\nfull = true\n", "unknown config section"},
		{"invalid duration", `timeout = "forever"`, "invalid duration"},
		{"invalid bool", `full = yes`, "expected boolean"},
		{"invalid int", `jobs = "4"`, "expected integer"},
		{"unterminated array", "exclude_rules = [\n  \"negation\"\n", "unterminated array"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseTOMLConfig(".tmt.toml", tc.src); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestCLIConfigAutoLoadOverrideAndDisable(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.org/cfgtest\n\ngo 1.26.0\n")
	write("calc.go", `package cfgtest
func Positive(x int) bool { return x > 0 }
`)
	write(".tmt.toml", `
[analyze]
patterns = ["."]
format = "json"
exclude_rules = ["negation"]
`)

	// 1. Auto-loads .tmt.toml from --dir (format=json, exclude_rules=["negation"]).
	var out, errOut bytes.Buffer
	code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--list"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("auto-load failed (code=%d): %s", code, errOut.String())
	}
	var rep campaign.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("expected JSON from .tmt.toml format=json, got %q: %v", out.String(), err)
	}
	for _, f := range rep.Findings {
		if f.Rule == "negation" {
			t.Fatalf("expected negation excluded by .tmt.toml, got %+v", f)
		}
	}

	// 2. CLI --format text overrides .tmt.toml format = "json".
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--format", "text"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("override failed (code=%d): %s", code, errOut.String())
	}
	if strings.HasPrefix(strings.TrimSpace(out.String()), "{") {
		t.Fatalf("expected text output overriding format=json, got: %s", out.String())
	}

	// 3. --no-config ignores .tmt.toml (outputs text and includes negation).
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--list", "--no-config", "."}, &out, &errOut)
	if code != 0 {
		t.Fatalf("--no-config failed (code=%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "x <= 0") {
		t.Fatalf("expected negation candidate when --no-config is set, got:\n%s", out.String())
	}

	// 4. --config and --no-config together must error.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--config", filepath.Join(dir, ".tmt.toml"), "--no-config", "--list"}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error, got code=%d stderr=%q", code, errOut.String())
	}

	// 5. Explicit missing --config must error.
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--config", filepath.Join(dir, "missing.toml"), "--list"}, &out, &errOut)
	if code != 1 {
		t.Fatalf("expected error for missing --config, got code=%d", code)
	}

	// 6. Unknown config key error includes running version string.
	badCfg := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(badCfg, []byte("[analyze]\nfuture_key = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", dir, "--config", badCfg, "--list"}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "unknown config key") || !strings.Contains(errOut.String(), "targeted-mutation-go") {
		t.Fatalf("expected unknown config key error with version, got code=%d stderr=%q", code, errOut.String())
	}

	// 7. v0.8.0 keys: after_abnormal_exit and verbose parse and apply cleanly.
	v08CfgPath := filepath.Join(dir, "v08.toml")
	if err := os.WriteFile(v08CfgPath, []byte("[analyze]\nafter_abnormal_exit = \"echo cleaned\"\nverbose = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fc, err := loadConfigFile(v08CfgPath)
	if err != nil {
		t.Fatalf("loadConfigFile failed: %v", err)
	}
	if fc.AfterAbnormalExit == nil || *fc.AfterAbnormalExit != "echo cleaned" {
		t.Fatalf("unexpected after_abnormal_exit: %v", fc.AfterAbnormalExit)
	}
	if fc.Verbose == nil || !*fc.Verbose {
		t.Fatalf("unexpected verbose: %v", fc.Verbose)
	}

	// 8. v0.9.1 keys: markdown_summary and ignore_likely_equivalent parse and apply cleanly.
	v091CfgPath := filepath.Join(dir, "v091.toml")
	if err := os.WriteFile(v091CfgPath, []byte("[analyze]\nformat = \"markdown\"\nmarkdown_summary = true\nignore_likely_equivalent = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fc91, err := loadConfigFile(v091CfgPath)
	if err != nil {
		t.Fatalf("loadConfigFile v091 failed: %v", err)
	}
	if fc91.MarkdownSummary == nil || !*fc91.MarkdownSummary {
		t.Fatalf("unexpected markdown_summary: %v", fc91.MarkdownSummary)
	}
	if fc91.IgnoreLikelyEquivalent == nil || !*fc91.IgnoreLikelyEquivalent {
		t.Fatalf("unexpected ignore_likely_equivalent: %v", fc91.IgnoreLikelyEquivalent)
	}
	// Explicit CLI =false overrides .tmt.toml =true.
	var cfg campaign.Config
	fmtVal := "text"
	blVal := ""
	showNV := false
	mdSum := false
	ignoreLE := false
	fc91.apply(&cfg, &fmtVal, &blVal, &showNV, &mdSum, &ignoreLE, map[string]bool{
		"markdown-summary":         true,
		"ignore-likely-equivalent": true,
	})
	if fmtVal != "markdown" || mdSum || ignoreLE {
		t.Fatalf("expected CLI =false to override .tmt.toml =true, got fmt=%q mdSum=%t ignoreLE=%t", fmtVal, mdSum, ignoreLE)
	}

	// End-to-end CLI =false override of auto-loaded .tmt.toml markdown_summary and ignore_likely_equivalent.
	e2eDir := t.TempDir()
	writeE2E := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(e2eDir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeE2E("go.mod", "module example.org/cfge2e\n\ngo 1.26.0\n")
	writeE2E("clamp.go", "package cfge2e\nfunc Clamp(x int) int {\n\tif x <= 0 {\n\t\treturn 0\n\t}\n\treturn x\n}\n")
	writeE2E("clamp_test.go", "package cfge2e\nimport \"testing\"\nfunc TestClamp(t *testing.T) { if Clamp(-1) != 0 || Clamp(2) != 2 { t.Fatal() } }\n")
	writeE2E(".tmt.toml", "[analyze]\npatterns = [\".\"]\ncomparison = \"boundary\"\nformat = \"markdown\"\nmarkdown_summary = true\nignore_likely_equivalent = true\n")

	out.Reset()
	errOut.Reset()
	code = Execute(context.Background(), []string{"analyze", "--dir", e2eDir, "--markdown-summary=false", "--ignore-likely-equivalent=false"}, &out, &errOut)
	if code != 2 {
		t.Fatalf("expected CLI --ignore-likely-equivalent=false to restore exit 2, got %d (stderr=%s)", code, errOut.String())
	}
	if strings.Contains(out.String(), "<details>") || !strings.Contains(out.String(), "## Findings") {
		t.Fatalf("expected CLI --markdown-summary=false to disable <details>, got:\n%s", out.String())
	}
}

func TestConfigCheckpointInputKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".tmt.toml")
	outside := filepath.Join(t.TempDir(), "table.txt")
	if err := os.WriteFile(path, []byte("[analyze]\ncheckpoint_include = [\"../fixtures\", '"+outside+"']\ncheckpoint_exclude = [\n  \"logs/**\", # generated\n  \"*.tmp\",\n]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := loadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(cfg campaign.Config, set ...string) campaign.Config {
		var format, baseline string
		var nonViable, summary, ignore bool
		flags := make(map[string]bool)
		for _, name := range set {
			flags[name] = true
		}
		file.apply(&cfg, &format, &baseline, &nonViable, &summary, &ignore, flags)
		return cfg
	}
	cfg := apply(campaign.Config{})
	if want := []string{filepath.Join(filepath.Dir(dir), "fixtures"), outside}; !slices.Equal(cfg.CheckpointInclude, want) {
		t.Errorf("checkpoint_include = %q, want %q", cfg.CheckpointInclude, want)
	}
	if want := []string{"logs/**", "*.tmp"}; !slices.Equal(cfg.CheckpointExclude, want) {
		t.Errorf("checkpoint_exclude = %q, want %q", cfg.CheckpointExclude, want)
	}
	cfg = apply(campaign.Config{CheckpointInclude: []string{"cli"}}, "checkpoint-include")
	if !slices.Equal(cfg.CheckpointInclude, []string{"cli"}) || len(cfg.CheckpointExclude) != 2 {
		t.Errorf("--checkpoint-include must replace only checkpoint_include: %+v", cfg)
	}
	cfg = apply(campaign.Config{CheckpointExclude: []string{"cli"}}, "checkpoint-exclude")
	if !slices.Equal(cfg.CheckpointExclude, []string{"cli"}) || len(cfg.CheckpointInclude) != 2 {
		t.Errorf("--checkpoint-exclude must replace only checkpoint_exclude: %+v", cfg)
	}
	if _, err := parseTOMLConfig(path, `checkpoint_include = "one"`); err == nil || !strings.Contains(err.Error(), "checkpoint_include: expected array") {
		t.Errorf("non-array value: %v", err)
	}
}

// Relative config paths follow the config file even when --dir and --config
// are themselves relative.
func TestConfigCheckpointIncludeWithRelativeDirectories(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	writeFiles(t, root, map[string]string{
		"proj/go.mod":       "module example.org/relative\n\ngo 1.26.0\n",
		"proj/.tmt.toml":    "[analyze]\ncheckpoint_include = [\"data\"]\n",
		"proj/data/a.txt":   "x",
		"shared.toml":       "[analyze]\ncheckpoint_include = [\"cases\"]\n",
		"cases/b.txt":       "x",
		"proj/local/c.txt":  "x",
		"proj/plain/ok.txt": "x",
	})
	for _, tc := range []struct {
		args       []string
		want, conf string
	}{
		{nil, filepath.Join(root, "proj", "data"), filepath.Join("proj", ".tmt.toml")},
		{[]string{"--config", "shared.toml"}, filepath.Join(root, "cases"), "shared.toml"},
		{[]string{"--checkpoint-include", "local"}, "local", filepath.Join("proj", ".tmt.toml")},
	} {
		var got campaign.Config
		var out, errOut bytes.Buffer
		args := append([]string{"analyze", "--dir", "proj", "--checkpoint", "run.jsonl"}, tc.args...)
		code := executeWithRunner(context.Background(), args, nil, &out, &errOut, func(_ context.Context, cfg campaign.Config) (campaign.Report, error) {
			got = cfg
			return campaign.Report{}, nil
		})
		if code != 0 || !slices.Equal(got.CheckpointInclude, []string{tc.want}) {
			t.Errorf("%v: exit %d, include %q, want %q (%s)", tc.args, code, got.CheckpointInclude, tc.want, &errOut)
		}
		if !slices.Contains(got.ExcludeCheckpointPaths, tc.conf) {
			t.Errorf("%v: config %q is not excluded from the fingerprint: %q", tc.args, tc.conf, got.ExcludeCheckpointPaths)
		}
	}
}

func TestCLICheckpointInputOptions(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) (int, string, campaign.Config, bool) {
		var got campaign.Config
		called := false
		var out, errOut bytes.Buffer
		code := executeWithRunner(context.Background(), append([]string{"analyze", "--dir", dir}, args...), nil, &out, &errOut,
			func(_ context.Context, cfg campaign.Config) (campaign.Report, error) {
				got, called = cfg, true
				return campaign.Report{}, nil
			})
		return code, errOut.String(), got, called
	}
	code, stderr, cfg, _ := run("--checkpoint=c", "--checkpoint-exclude=a/**", "--checkpoint-exclude", "b", "--checkpoint-include", ".")
	if code != 0 || !slices.Equal(cfg.CheckpointExclude, []string{"a/**", "b"}) || !slices.Equal(cfg.CheckpointInclude, []string{"."}) {
		t.Errorf("exit %d, %+v, %s", code, cfg, stderr)
	}
	for _, tc := range []struct{ flag, want string }{
		{"--checkpoint-exclude=", "pattern must not be empty"},
		{"--checkpoint-exclude=a/[", "invalid --checkpoint-exclude"},
		{"--checkpoint-include=", "path must not be empty"},
		{"--checkpoint-include=missing", "invalid --checkpoint-include"},
	} {
		if code, stderr, _, called := run("--checkpoint=c", tc.flag); code != 1 || called || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s: exit %d, ran %t, stderr %q", tc.flag, code, called, stderr)
		}
		if code, stderr, _, called := run("--checkpoint=c", "--report-only", tc.flag); code != 0 || !called {
			t.Errorf("%s with --report-only: exit %d, stderr %q", tc.flag, code, stderr)
		}
	}
}

// Editing a display setting in .tmt.toml keeps the checkpoint; editing one
// that affects verdicts does not.
func TestConfigEditsAndCheckpointReuse(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":       "module example.org/configedit\n\ngo 1.26.0\n",
		"rule.go":      "package configedit\n\nfunc Big(x int) bool { return x >= 10 }\n",
		"rule_test.go": "package configedit\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) {\n\tif Big(9) || !Big(10) {\n\t\tt.Fatal()\n\t}\n}\n",
		".tmt.toml":    "[analyze]\ncomparison = \"boundary\"\n",
	})
	args := []string{"--checkpoint=" + filepath.Join(t.TempDir(), "run.jsonl"), "."}
	if first, code := analyzeJSON(t, dir, args...); code != 0 || first.Killed == 0 {
		t.Fatalf("exit %d, %+v", code, first)
	}
	writeFiles(t, dir, map[string]string{".tmt.toml": "[analyze]\ncomparison = \"boundary\"\nformat = \"markdown\"\nshow_killed = true\n"})
	if resumed, code := analyzeJSON(t, dir, args...); code != 0 || resumed.Resumed == 0 {
		t.Fatalf("display-only edit: exit %d, %+v", code, resumed)
	}
	writeFiles(t, dir, map[string]string{".tmt.toml": "[analyze]\ncheckpoint_exclude = [\"*.log\"]\ncomparison = \"boundary\"\n"})
	var out, errOut bytes.Buffer
	if code := Execute(context.Background(), append([]string{"analyze", "--dir", dir}, args...), &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "checkpoint_exclude changed") {
		t.Fatalf("changed checkpoint_exclude: exit %d, %s", code, &errOut)
	}
}
