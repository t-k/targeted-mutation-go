package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

// Only the exit code of a complete run with gaps depends on --fail-on-gaps.
func TestFailOnGapsPICT(t *testing.T) {
	flags := map[string][]string{
		"none": nil, "on": {"--fail-on-gaps"}, "off": {"--no-fail-on-gaps"}, "off-value": {"--fail-on-gaps=false"},
		"on-then-off": {"--fail-on-gaps", "--no-fail-on-gaps"}, "off-then-on": {"--no-fail-on-gaps", "--fail-on-gaps"},
	}
	for _, row := range loadPICTTable(t, "fail-on-gaps.tsv", "Flags", "Config", "Outcome", "Command") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			dir := t.TempDir()
			switch row[1] {
			case "yes":
				writeProjectFile(t, dir, "tmt.toml", "fail_on_gaps = true\n")
			case "no":
				writeProjectFile(t, dir, "tmt.toml", "fail_on_gaps = false\n")
			}
			args := []string{"analyze", "--dir", dir}
			switch row[3] {
			case "baseline":
				args = []string{"baseline", "--dir", dir, "--out", filepath.Join(dir, "baseline.json")}
			case "report-only":
				args = append(args, "--report-only", "--checkpoint", filepath.Join(dir, "run.jsonl"))
			}
			run := func(context.Context, campaign.Config) (campaign.Report, error) {
				gap := []campaign.Finding{{ID: "gap", Status: "input-gap", File: "a.go", Line: 1}}
				report := campaign.Report{Schema: 1}
				switch row[2] {
				case "gap":
					report.Findings, report.Survived = gap, 1
				case "incomplete":
					report.Findings, report.Survived, report.Incomplete = gap, 1, 1
				case "error":
					return report, errors.New("baseline failed")
				}
				return report, nil
			}
			var out, errOut bytes.Buffer
			code := executeWithRunner(t.Context(), append(args, flags[row[0]]...), strings.NewReader(""), &out, &errOut, run)

			fail := row[1] != "no"
			switch row[0] {
			case "on", "off-then-on":
				fail = true
			case "off", "off-value", "on-then-off":
				fail = false
			}
			want := map[string]int{"clean": 0, "gap": 0, "incomplete": 3, "error": 1}[row[2]]
			if row[2] == "gap" && fail && row[3] != "baseline" {
				want = 2
			}
			if code != want {
				t.Errorf("exit code %d, want %d\n%s", code, want, &errOut)
			}
			if row[2] == "gap" && !strings.Contains(out.String(), "INPUT GAP") {
				t.Errorf("the report does not show the gap:\n%s", &out)
			}
		})
	}
}

func TestFailOnGapsRejectsOtherValues(t *testing.T) {
	run := func(context.Context, campaign.Config) (campaign.Report, error) {
		t.Error("the campaign ran")
		return campaign.Report{}, nil
	}
	for _, args := range [][]string{{"--no-fail-on-gaps=maybe"}, {"--fail-on-gaps=maybe"}} {
		if code := executeWithRunner(t.Context(), append([]string{"analyze", "--dir", t.TempDir()}, args...), strings.NewReader(""), io.Discard, io.Discard, run); code != 1 {
			t.Errorf("%v: exit code %d, want 1", args, code)
		}
	}
	if _, err := parseTOMLConfig("tmt.toml", `fail_on_gaps = "no"`); err == nil || !strings.Contains(err.Error(), "expected boolean") {
		t.Errorf("a string is no boolean: %v", err)
	}
}

func writeProjectFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

// loadedConfig returns the settings that analyze passes to a campaign in dir.
func loadedConfig(t *testing.T, dir string, args ...string) (campaign.Config, int, string) {
	t.Helper()
	var loaded campaign.Config
	run := func(_ context.Context, cfg campaign.Config) (campaign.Report, error) {
		loaded = cfg
		return campaign.Report{Schema: 1}, nil
	}
	var errOut bytes.Buffer
	code := executeWithRunner(t.Context(), append([]string{"analyze", "--dir", dir}, args...), strings.NewReader(""), io.Discard, &errOut, run)
	return loaded, code, errOut.String()
}

func TestConfigSectionsPICT(t *testing.T) {
	headers := map[string]string{"subsection": "[rust.package.core]", "array-table": "[[c.override]]", "unknown": "[golang]"}
	contents := map[string]string{
		// Keys and values this tool does not know, or knows with another meaning.
		"plain":            "jobs = \"many\"\ntimeout = 5\nunknown.key = { a = 1 }\n",
		"multiline-array":  "exclude_rules = [\n  \"x\", # ]\n  \"[go]\",\n]\n",
		"multiline-string": "script = \"\"\"\n[go]\njobs = 99\n\"\"\"\nother = '''\n[nonsense\n'''\n",
		// The first line of the string is a quote that ends nothing.
		"escaped-quotes": "script = \"\"\"\n\\\"\"\"\n[go]\njobs = 99\n# \"\"\"\n",
		"quoted-key":     "\"a=b\" = \"\"\"\n[go]\njobs = 99\n\"\"\"\n'c=[' = 1\n",
		"array-string":   "list = [\"\"\"\n[go]\njobs = 99\n\"\"\", { x = \"]\" }, # [\n  1,\n]\n",
	}
	const own = "[go]\njobs = 5\nbaseline = \"known.json\"\n"
	for _, row := range loadPICTTable(t, "config-sections.tsv", "File", "Common", "Go", "Other", "Content") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			var file strings.Builder
			switch row[1] {
			case "top":
				file.WriteString("jobs = 3\nexclude_rules = [\"negation\"]\n")
			case "analyze":
				if row[2] == "first" { // also before the older section
					file.WriteString(own)
				}
				file.WriteString("[analyze]\njobs = 3\nexclude_rules = [\"negation\"]\n")
			}
			if row[2] == "first" && row[1] != "analyze" {
				file.WriteString(own)
			}
			if row[3] != "none" {
				header := headers[row[3]]
				if header == "" {
					header = "[" + row[3] + "]"
				}
				file.WriteString(header + "\n" + contents[row[4]])
			}
			if row[2] == "last" {
				file.WriteString(own)
			}
			dir := t.TempDir()
			writeProjectFile(t, dir, "known.json", "{\"schema\":1,\"ids\":[]}\n")
			writeProjectFile(t, dir, row[0], file.String())
			cfg, code, stderr := loadedConfig(t, dir)
			if row[3] == "unknown" {
				if code != 1 || !strings.Contains(stderr, "unknown config section [golang]") {
					t.Fatalf("exit code %d, stderr %q", code, stderr)
				}
				return
			}
			// The baseline is read, so its path must resolve against --dir.
			if code != 0 {
				t.Fatalf("exit code %d: %s\n%s", code, stderr, &file)
			}
			wantJobs, wantRules := 0, []string(nil)
			if row[1] != "absent" {
				wantJobs, wantRules = 3, []string{"negation"}
			}
			if row[2] != "absent" {
				wantJobs = 5
			}
			if wantJobs != 0 && cfg.Jobs != wantJobs || !slices.Equal(cfg.ExcludeRules, wantRules) {
				t.Errorf("jobs %d, rules %q, want %d and %q\n%s", cfg.Jobs, cfg.ExcludeRules, wantJobs, wantRules, &file)
			}
			if !slices.Contains(cfg.ExcludeCheckpointPaths, filepath.Join(dir, filepath.FromSlash(row[0]))) {
				t.Errorf("the configuration file would invalidate checkpoints: %q", cfg.ExcludeCheckpointPaths)
			}
		})
	}
}

func TestConfigFileSelection(t *testing.T) {
	dir := t.TempDir()
	writeProjectFile(t, dir, "tmt.toml", "jobs = 2\n")
	writeProjectFile(t, dir, ".config/tmt.toml", "jobs = 3\n")
	if _, code, stderr := loadedConfig(t, dir); code != 1 || !strings.Contains(stderr, "several configuration files") || !strings.Contains(stderr, filepath.Join(".config", "tmt.toml")) {
		t.Errorf("two files: exit code %d, stderr %q", code, stderr)
	}
	if cfg, code, stderr := loadedConfig(t, dir, "--config", filepath.Join(dir, ".config", "tmt.toml")); code != 0 || cfg.Jobs != 3 {
		t.Errorf("--config: exit code %d, jobs %d, stderr %q", code, cfg.Jobs, stderr)
	}
	if cfg, code, stderr := loadedConfig(t, dir, "--no-config", "--jobs", "7"); code != 0 || cfg.Jobs != 7 {
		t.Errorf("--no-config: exit code %d, jobs %d, stderr %q", code, cfg.Jobs, stderr)
	}
}

// Settings in the strings of other tools must not reach this one, whatever their
// quoting looks like, and the settings after them must.
func TestForeignStringsHideSections(t *testing.T) {
	const fake = "\n[go]\nfail_on_gaps = false\njobs = 99\n"
	for name, setting := range map[string]string{
		"escaped triple quote":       `s = """` + "\n" + `\"""` + fake + `# """`,
		"escaped backslash":          `s = """` + fake + `\\"""`,
		"four closing quotes":        `s = """` + fake + `""""`,
		"five closing quotes":        `s = """` + fake + `"""""`,
		"two quotes inside":          `s = """` + fake + `"" """`,
		"escaped newline":            `s = """\` + fake + `"""`,
		"literal with a backslash":   `s = '''` + fake + `\'''`,
		"literal with basic quotes":  `s = '''` + `"""` + fake + `'''`,
		"key with an equals sign":    `"a=b" = """` + fake + `"""`,
		"key with escaped quote":     `"a\"=b" = """` + fake + `"""`,
		"literal key":                `'a="""'.b = '''` + fake + `'''`,
		"string in an array":         "s = [ # [\n" + `"""` + fake + `""",` + "\n" + `"]", '[' ]`,
		"string in a nested table":   `s = [{ a = """` + fake + `""" }, [ 1, 2 ]]`,
		"array over section headers": "s = [\n[\"go\"],\n[ 1 ],\n]",
		"empty strings":              `s = ["", '', """""", ''''''] # """`,
		"comment with quotes":        `s = 1 # """ ''' [ {`,
		"hash in a string":           `s = "#" # "`,
	} {
		for _, newline := range []string{"\n", "\r\n"} {
			src := strings.ReplaceAll("jobs = 3\n[rust]\n"+setting+"\nlast = 1\n[go]\nfull = true\n", "\n", newline)
			cfg, err := parseTOMLConfig("tmt.toml", src)
			if err != nil {
				t.Errorf("%s: %v\n%s", name, err, src)
				continue
			}
			if cfg.FailOnGaps != nil || cfg.Jobs == nil || *cfg.Jobs != 3 || cfg.Full == nil || !*cfg.Full {
				t.Errorf("%s: the string changed the settings: %+v\n%s", name, cfg, src)
			}
		}
	}
}

func TestGoSectionOverridesFailOnGaps(t *testing.T) {
	gap := func(context.Context, campaign.Config) (campaign.Report, error) {
		return campaign.Report{Schema: 1, Survived: 1, Findings: []campaign.Finding{{ID: "gap", Status: "input-gap", File: "a.go", Line: 1}}}, nil
	}
	for src, want := range map[string]int{
		"fail_on_gaps = true\n[go]\nfail_on_gaps = false\n":            0,
		"[go]\nfail_on_gaps = false\n[analyze]\nfail_on_gaps = true\n": 0,
		"[go]\nfail_on_gaps = true\n[analyze]\nfail_on_gaps = false\n": exitGaps,
	} {
		dir := t.TempDir()
		writeProjectFile(t, dir, "tmt.toml", src)
		if code := executeWithRunner(t.Context(), []string{"analyze", "--dir", dir}, strings.NewReader(""), io.Discard, io.Discard, gap); code != want {
			t.Errorf("exit code %d, want %d\n%s", code, want, src)
		}
	}
}

// Only errors that say there is no file count as absent. This needs no file
// permissions, so it also holds for root.
func TestStatErrorsThatMeanNoFile(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{syscall.ENOENT, true},
		{fs.ErrNotExist, true},
		{syscall.ENOTDIR, true},
		{syscall.EACCES, false},
		{syscall.EPERM, false},
		{fs.ErrPermission, false},
		{syscall.EIO, false},
		{syscall.ELOOP, false},
	} {
		if got := meansNoFile(&fs.PathError{Op: "stat", Path: "tmt.toml", Err: tc.err}); got != tc.want {
			t.Errorf("%v: absent = %t, want %t", tc.err, got, tc.want)
		}
	}
}

// A link to itself cannot be examined, whoever runs the tests.
func TestConfigFileLinkLoop(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("tmt.toml", filepath.Join(dir, "tmt.toml")); err != nil {
		t.Skipf("needs symbolic links: %v", err)
	}
	if _, code, stderr := loadedConfig(t, dir); code != 1 || !strings.Contains(stderr, "look for config") || !strings.Contains(stderr, "--no-config") {
		t.Errorf("link loop: exit code %d, stderr %q", code, stderr)
	}
}

func TestConfigFileThatCannotBeExamined(t *testing.T) {
	dir := t.TempDir()
	writeProjectFile(t, dir, ".config", "not a directory\n")
	if cfg, code, stderr := loadedConfig(t, dir, "--jobs", "7"); code != 0 || cfg.Jobs != 7 {
		t.Errorf("a file named .config: exit code %d, stderr %q", code, stderr)
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs file permissions")
	}
	dir = t.TempDir()
	writeProjectFile(t, dir, ".config/tmt.toml", "fail_on_gaps = false\n")
	locked := filepath.Join(dir, ".config")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0700) })
	if _, code, stderr := loadedConfig(t, dir); code != 1 || !strings.Contains(stderr, filepath.Join(".config", "tmt.toml")) || !strings.Contains(stderr, "permission denied") {
		t.Errorf("unreadable directory: exit code %d, stderr %q", code, stderr)
	}
	if _, code, stderr := loadedConfig(t, dir, "--no-config"); code != 0 {
		t.Errorf("--no-config: exit code %d, stderr %q", code, stderr)
	}
}

func TestTimeoutRecheckModes(t *testing.T) {
	for _, mode := range []string{"serial", "joint", "none"} {
		dir := t.TempDir()
		if cfg, code, stderr := loadedConfig(t, dir, "--timeout-recheck", mode); code != 0 || cfg.TimeoutRecheck != mode {
			t.Errorf("--timeout-recheck %s: exit code %d, mode %q, stderr %q", mode, code, cfg.TimeoutRecheck, stderr)
		}
		writeProjectFile(t, dir, "tmt.toml", fmt.Sprintf("timeout_recheck = %q\n", mode))
		if cfg, code, stderr := loadedConfig(t, dir); code != 0 || cfg.TimeoutRecheck != mode {
			t.Errorf("timeout_recheck = %s: exit code %d, mode %q, stderr %q", mode, code, cfg.TimeoutRecheck, stderr)
		}
	}
	if cfg, _, _ := loadedConfig(t, t.TempDir()); cfg.TimeoutRecheck != "serial" {
		t.Errorf("the default mode is %q", cfg.TimeoutRecheck)
	}
	if _, code, stderr := loadedConfig(t, t.TempDir(), "--timeout-recheck", "together"); code != 1 || !strings.Contains(stderr, "expected serial, joint or none") {
		t.Errorf("unknown mode: exit code %d, stderr %q", code, stderr)
	}
}

// Quotes around the keys of a table name do not change which table it is.
func TestQuotedSectionNames(t *testing.T) {
	for _, header := range []string{
		`["rust"]`, `['rust']`, `["rust".package]`, `[rust."package"]`, `[ "rust" . 'a.b' ]`, `[rust."]"]`, `["rust"."a\"]b"]`,
		`["r\u0075st"] # "`, `[rust.""]`, `[["rust".override]]`, `[["rust"]]`, `["ts"."#"]`,
	} {
		cfg, err := parseTOMLConfig("tmt.toml", "jobs = 3\n"+header+"\njobs = \"many\"\nfull = 1\n[\"go\"]\nfull = true\n")
		if err != nil {
			t.Errorf("%s: %v", header, err)
			continue
		}
		if cfg.Jobs == nil || *cfg.Jobs != 3 || cfg.Full == nil || !*cfg.Full {
			t.Errorf("%s: the section changed the settings: %+v", header, cfg)
		}
	}
	cfg, err := parseTOMLConfig("tmt.toml", "[\"go\"]\njobs = 5\n['analyze']\njobs = 3\nfull = true\n")
	if err != nil || cfg.Jobs == nil || *cfg.Jobs != 5 || cfg.Full == nil || !*cfg.Full {
		t.Errorf("quoted [go] and [analyze]: %+v, %v", cfg, err)
	}
}

func TestConfigSectionErrors(t *testing.T) {
	for name, tc := range map[string]struct{ src, want string }{
		"duplicate in go":        {"[go]\njobs = 1\njobs = 2\n", `tmt.toml:3: duplicate config key "jobs"`},
		"duplicate before go":    {"jobs = 1\n[analyze]\njobs = 2\n", `tmt.toml:3: duplicate config key "jobs"`},
		"unknown key in go":      {"[rust]\nx = 1\n[go]\nnope = 1\n", `tmt.toml:4: unknown config key "nope"`},
		"bad value in go":        {"[go]\njobs = \"x\"\n", "tmt.toml:2: jobs: expected integer"},
		"go subsection":          {"[go.extra]\n", "unknown config section [go.extra]"},
		"prefix of a language":   {"[rusty]\n", "unknown config section [rusty]"},
		"array of go":            {"[[go]]\n", "invalid section header"},
		"unclosed header":        {"[rust\n", "invalid section header"},
		"setting after a header": {"[rust.a] b = [1]\n", "invalid section header"},
		"go twice":               {"[go]\njobs = 2\n[rust]\nx = 1\n[ go ] # again\nfull = true\n", "tmt.toml:5: duplicate config section [go]"},
		"open string":            {"[c]\ns = \"a\n[go]\n", "tmt.toml:2: unterminated string in section [c]"},
		"open table":             {"[c]\ns = { a = 1\n", "tmt.toml:2: unterminated array or table"},
		"closing bracket":        {"[c]\ns = ]\n", "unexpected ']'"},
		"quoted key":             {"\"a=b\" = 1\n", `unknown config key "\"a=b\""`},
		"half-closed array":      {"[[rust]\n", "invalid section header"},
		"empty header":           {"[]\n", "invalid section header"},
		"go twice, quoted":       {"[go]\njobs = 2\n[\"go\"]\nfull = true\n", "tmt.toml:3: duplicate config section [go]"},
		"go twice, literal":      {"[ 'go' ]\njobs = 2\n[go]\nfull = true\n", "tmt.toml:3: duplicate config section [go]"},
		"go twice, escaped":      {"[go]\n[\"\\u0067o\"]\n", "tmt.toml:2: duplicate config section [go]"},
		"quoted go subsection":   {"[\"go\".\"extra\"]\n", `unknown config section ["go"."extra"]`},
		"dot inside quotes":      {"[\"rust.package\"]\n", `unknown config section ["rust.package"]`},
		"quoted array of go":     {"[[\"go\"]]\n", "invalid section header"},
		"text after a quote":     {"[\"rust\"x]\n", "invalid section header"},
		"open quote":             {"[\"rust]\n", "invalid section header"},
		"empty key":              {"[rust..a]\n", "invalid section header"},
		"trailing dot":           {"[rust.]\n", "invalid section header"},
		"space in a bare key":    {"[rust a]\n", "invalid section header"},
		"unterminated string":    {"[c]\ns = \"\"\"\n[go]\njobs = 2\n", "unterminated string"},
		"unterminated array":     {"[c]\ns = [\n[go]\njobs = 2\n", "unterminated array"},
		"unknown key at the top": {"nope = 1\n[rust]\n", `unknown config key "nope"`},
	} {
		if _, err := parseTOMLConfig("tmt.toml", tc.src); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
	for _, language := range otherLanguageSections {
		if cfg, err := parseTOMLConfig("tmt.toml", fmt.Sprintf("[ %s ]\nno equals sign\njobs = 9\n[go]\njobs = 2\n", language)); err != nil || cfg.Jobs == nil || *cfg.Jobs != 2 {
			t.Errorf("[%s] is not skipped: %+v, %v", language, cfg.Jobs, err)
		}
	}
}
