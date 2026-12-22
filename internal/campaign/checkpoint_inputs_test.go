package campaign

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
)

// inputsProject is a module with one selected package (target), plus files a
// test could read from elsewhere.
type inputsProject struct {
	base, mod string
	env       goEnvironment
	cfg       Config
}

func newInputsProject(t *testing.T) *inputsProject {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := &inputsProject{base: base, mod: filepath.Join(base, "mod")}
	fixture(t, p.mod, "go.mod", "module example.org/inputs\n\ngo 1.26.0\n")
	fixture(t, p.mod, "target/rule.go", "package target\n\nfunc Big(x int) bool { return x >= 10 }\n")
	fixture(t, p.mod, "target/rule_test.go", "package target\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) { Big(1) }\n")
	fixture(t, p.mod, "other/other.go", "package other\n")
	fixture(t, p.mod, "shared/keep.txt", "keep\n")
	fixture(t, base, "outside/keep.txt", "keep\n")
	p.cfg = Config{Dir: p.mod, Patterns: []string{"./target"}, Jobs: 1, Timeout: 30 * time.Second, BuildTimeout: time.Minute}
	return p
}

func (p *inputsProject) fingerprint(t *testing.T, warn io.Writer) (string, map[string]string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if p.env.GOVERSION == "" {
		env, err := environment(ctx, p.cfg.Dir)
		if err != nil {
			t.Fatal(err)
		}
		p.env = env
	}
	s := session{cfg: p.cfg, env: p.env}
	s.cfg.Warn = warn
	return s.campaignFingerprint(ctx, filepath.Join(p.base, "journal.jsonl"))
}

func (p *inputsProject) mustFingerprint(t *testing.T) string {
	t.Helper()
	fp, _, err := p.fingerprint(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

// expectChange runs change and checks whether it alters the fingerprint.
func (p *inputsProject) expectChange(t *testing.T, what string, want bool, change func()) {
	t.Helper()
	before := p.mustFingerprint(t)
	change()
	if got := p.mustFingerprint(t) != before; got != want {
		t.Errorf("%s: fingerprint changed = %t, want %t", what, got, want)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
}

func TestCheckpointInputsPICT(t *testing.T) {
	for _, row := range loadPICTTable(t, "checkpoint-inputs.tsv", "Location", "Kind", "Change", "Override") {
		t.Run(strings.Join(row, "/"), func(t *testing.T) {
			t.Parallel()
			location, kind, change, override := row[0], row[1], row[2], row[3]
			p := newInputsProject(t)
			dir := map[string]string{
				"in_pkg": filepath.Join(p.mod, "target"), "sibling_dir": filepath.Join(p.mod, "shared"),
				"root_dir": p.mod, "other_pkg_dir": filepath.Join(p.mod, "other"), "outside_mod": filepath.Join(p.base, "outside"),
			}[location]
			file := filepath.Join(dir, map[string]string{
				"non_go": "cases.txt", "testdata_go": "testdata/golden.go", "unrelated_go": "extra.go", "symlink_file": "link.txt",
			}[kind])
			linked := filepath.Join(p.base, "linked.txt")
			write := func(content string) {
				if kind != "symlink_file" {
					fixture(t, filepath.Dir(file), filepath.Base(file), content)
					return
				}
				fixture(t, p.base, "linked.txt", content)
				if _, err := os.Lstat(file); err != nil {
					symlink(t, linked, file)
				}
			}
			if change != "add" {
				write("package extra\n")
			}
			switch override {
			case "exclude":
				p.cfg.CheckpointExclude = []string{"**/" + filepath.Base(file)}
			case "include":
				p.cfg.CheckpointInclude = []string{dir}
			}
			want := true
			switch {
			case override == "exclude":
				want = false
			case override == "none" && (location == "outside_mod" || kind == "unrelated_go"):
				want = false
			}
			p.expectChange(t, "no edit", false, func() {})
			p.expectChange(t, change, want, func() {
				if change == "remove" {
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
					return
				}
				write("package extra // edited\n")
			})
		})
	}
}

// A test in one package reads expectations from a directory next to it. After
// the expectations are weakened, a saved kill no longer holds.
func TestCheckpointSharedExpectationsInvalidateSavedKill(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/sharedcases\n\ngo 1.26.0\n")
	fixture(t, dir, "target/rule.go", "package target\n\nfunc Big(x int) bool { return x >= 10 }\n")
	fixture(t, dir, "target/rule_test.go", `package target

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestBig(t *testing.T) {
	raw, err := os.ReadFile("../shared/cases.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var x int
		var want bool
		if _, err := fmt.Sscan(line, &x, &want); err != nil {
			t.Fatal(err)
		}
		if Big(x) != want {
			t.Errorf("Big(%d) = %t", x, !want)
		}
	}
}
`)
	fixture(t, dir, "shared/helper.go", "package shared\n")
	fixture(t, dir, "shared/cases.txt", "9 false\n10 true\n")
	cfg := Config{Dir: dir, Patterns: []string{"./target"}, Comparison: "boundary", Conventional: true, Jobs: 1,
		Timeout: 15 * time.Second, Checkpoint: filepath.Join(t.TempDir(), "campaign.jsonl")}
	first, err := Run(t.Context(), cfg)
	if err != nil || first.Killed != 1 || first.Survived != 0 {
		t.Fatalf("first run: %+v, %v", first, err)
	}
	fixture(t, dir, "shared/helper.go", "package shared\n\nconst unrelated = 1\n")
	resumed, err := Run(t.Context(), cfg)
	if err != nil || resumed.Resumed != 1 {
		t.Fatalf("an unrelated Go file must not invalidate the checkpoint: %+v, %v", resumed, err)
	}
	fixture(t, dir, "shared/cases.txt", "5 false\n20 true\n")
	if stale, err := Run(t.Context(), cfg); !errors.Is(err, checkpoint.ErrFingerprint) {
		t.Fatalf("weakened expectations reused the checkpoint: %+v, %v", stale, err)
	}
	cfg.CheckpointReset = true
	reset, err := Run(t.Context(), cfg)
	if err != nil || reset.Killed != 0 || reset.Survived != 1 || reset.Resumed != 0 {
		t.Fatalf("after reset: %+v, %v", reset, err)
	}
}

func TestCheckpointInputsCoverWorkspaceAndReplacedModules(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.base, "ws/go.work", "go 1.26.0\n\nuse (\n\t./app\n\t./tools\n)\n")
	fixture(t, p.base, "ws/app/go.mod", "module example.org/app\n\ngo 1.26.0\n\nrequire example.org/ext v0.0.0\n\nreplace example.org/ext => ../../ext\n")
	fixture(t, p.base, "ws/app/app.go", "package app\n\nimport \"example.org/ext\"\n\nfunc Big(x int) bool { return x >= ext.Limit }\n")
	fixture(t, p.base, "ws/app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) { Big(1) }\n")
	fixture(t, p.base, "ws/tools/go.mod", "module example.org/tools\n\ngo 1.26.0\n")
	fixture(t, p.base, "ws/tools/data/table.txt", "1\n")
	fixture(t, p.base, "ext/go.mod", "module example.org/ext\n\ngo 1.26.0\n")
	fixture(t, p.base, "ext/ext.go", "package ext\n\nconst Limit = 10\n")
	fixture(t, p.base, "ext/assets/table.txt", "1\n")
	fixture(t, p.base, "ext/cmd/main.go", "package main\n\nfunc main() {}\n")
	p.cfg.Dir, p.cfg.Patterns = filepath.Join(p.base, "ws", "app"), []string{"."}

	edit := func(name, content string) func() { return func() { fixture(t, p.base, name, content) } }
	p.expectChange(t, "fixture of an unselected workspace module", true, edit("ws/tools/data/table.txt", "2\n"))
	p.expectChange(t, "fixture of a replaced module", true, edit("ext/assets/table.txt", "2\n"))
	p.expectChange(t, "source of a replaced dependency", true, edit("ext/ext.go", "package ext\n\nconst Limit = 11\n"))
	p.expectChange(t, "unused command of a replaced module", false, edit("ext/cmd/main.go", "package main\n\nfunc main() { println() }\n"))
}

func TestCheckpointExcludeKeepsRequiredInputs(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.mod, "target/embed.go", "package target\n\nimport _ \"embed\"\n\n//go:embed limits.json\nvar limits string\n")
	fixture(t, p.mod, "target/limits.json", "{}\n")
	fixture(t, p.mod, "target/notes.txt", "notes\n")
	p.cfg.CheckpointExclude = []string{"**", "*", "./target/**", "*.go", "*.json"}
	edit := func(name, content string) func() { return func() { fixture(t, p.mod, name, content) } }
	p.expectChange(t, "excluded fixture", false, edit("target/notes.txt", "edited\n"))
	p.expectChange(t, "embedded file", true, edit("target/limits.json", "{\"a\":1}\n"))
	p.expectChange(t, "target source", true, edit("target/rule.go", "package target\n\nfunc Big(x int) bool { return x >= 11 }\n"))
	p.expectChange(t, "target test", true, edit("target/rule_test.go", "package target\n\nimport \"testing\"\n\nfunc TestBig(t *testing.T) { Big(2) }\n"))
	p.expectChange(t, "go.mod", true, edit("go.mod", "module example.org/inputs\n\ngo 1.26.1\n"))
}

// Naming a file explicitly wins over a broad exclusion.
func TestCheckpointIncludeOverridesExclude(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.mod, "logs/golden/a.log", "1\n")
	fixture(t, p.mod, "logs/run.log", "1\n")
	p.cfg.CheckpointExclude = []string{"*.log", "logs/**"}
	p.cfg.CheckpointInclude = []string{"logs/golden"}
	p.expectChange(t, "excluded", false, func() { fixture(t, p.mod, "logs/run.log", "2\n") })
	p.expectChange(t, "excluded and included", true, func() { fixture(t, p.mod, "logs/golden/a.log", "2\n") })
}

// Files that sit in a selected package but are left out by build constraints
// are not compiled, yet a test can still read them.
func TestCheckpointInputsCoverConstrainedPackageFiles(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.mod, "target/gen.go", "//go:build ignore\n\npackage main\n")
	p.expectChange(t, "ignored Go file", true, func() {
		fixture(t, p.mod, "target/gen.go", "//go:build ignore\n\npackage main\n\nfunc main() {}\n")
	})
	p.cfg.CheckpointExclude = []string{"target/gen.go"}
	p.expectChange(t, "excluded ignored Go file", false, func() {
		fixture(t, p.mod, "target/gen.go", "//go:build ignore\n\npackage main\n")
	})
}

func TestCheckpointExcludePatternBases(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	p.cfg.Dir, p.cfg.Patterns = filepath.Join(p.mod, "target"), []string{"."}
	counter := 0
	for _, tc := range []struct {
		pattern  string
		excluded bool
	}{
		{"../shared/**", true},   // relative to --dir
		{"shared/**", true},      // relative to the module root
		{"shared", true},         // directory basename
		{"cases.txt", true},      // file basename
		{"./cases.txt", false},   // only target/cases.txt
		{"shared/*.json", false}, // different extension
	} {
		p.cfg.CheckpointExclude = []string{tc.pattern}
		fixture(t, p.mod, "shared/cases.txt", "same\n")
		p.expectChange(t, tc.pattern, !tc.excluded, func() {
			counter++
			fixture(t, p.mod, "shared/cases.txt", strings.Repeat("x", counter))
		})
	}
}

func TestCheckpointInputsTolerateUnreadablePaths(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs enforced Unix permissions")
	}
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.mod, "private/secret.txt", "s\n")
	fixture(t, p.mod, "shared/locked.txt", "s\n")
	private, locked := filepath.Join(p.mod, "private"), filepath.Join(p.mod, "shared", "locked.txt")
	for path, mode := range map[string]os.FileMode{private: 0, locked: 0} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0700) })

	var warn bytes.Buffer
	blocked, _, err := p.fingerprint(t, &warn)
	if err != nil {
		t.Fatalf("unreadable fixtures must not stop the campaign: %v", err)
	}
	for _, want := range []string{"warning: cannot read", `"private"`, `"shared/locked.txt"`} {
		if !strings.Contains(warn.String(), want) {
			t.Errorf("warning lacks %q: %s", want, &warn)
		}
	}
	if again := p.mustFingerprint(t); again != blocked {
		t.Error("unreadable paths make the fingerprint unstable")
	}
	for _, include := range []string{private, locked} {
		p.cfg.CheckpointInclude = []string{include}
		if _, _, err := p.fingerprint(t, nil); err == nil || !errors.Is(err, os.ErrPermission) {
			t.Errorf("--checkpoint-include %s: err = %v, want a permission error", include, err)
		}
	}
	p.cfg.CheckpointInclude = nil
	if err := os.Chmod(private, 0700); err != nil {
		t.Fatal(err)
	}
	if p.mustFingerprint(t) == blocked {
		t.Error("a directory that became readable did not change the fingerprint")
	}
}

func TestCheckpointInputsDirectorySymlinks(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.base, "outside/lib.go", "package lib\n")
	symlink(t, p.base, filepath.Join(p.mod, "shared", "up"))
	symlink(t, "..", filepath.Join(p.mod, "shared", "loop"))
	symlink(t, "../other", filepath.Join(p.mod, "shared", "pkg"))
	symlink(t, "../outside", filepath.Join(p.mod, "external"))

	var warn bytes.Buffer
	if _, _, err := p.fingerprint(t, &warn); err != nil {
		t.Fatalf("a symlink above the module must not stop the campaign: %v", err)
	}
	if !strings.Contains(warn.String(), `"shared/up"`) || strings.Contains(warn.String(), "loop") {
		t.Errorf("unexpected warning: %s", &warn)
	}
	p.expectChange(t, "file above the module", false, func() { fixture(t, p.base, "noise.txt", "x") })
	p.expectChange(t, "Go file linked inside the module", false, func() { fixture(t, p.mod, "other/other.go", "package other // v2\n") })
	p.expectChange(t, "Go file linked outside the module", true, func() { fixture(t, p.base, "outside/lib.go", "package lib // v2\n") })
	p.expectChange(t, "retargeted link", true, func() {
		link := filepath.Join(p.mod, "shared", "up")
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		symlink(t, filepath.Dir(p.base), link)
	})
	// Tests see through a testdata link, including its Go files, even though
	// the same directory was already scanned without them.
	symlink(t, "../../other", filepath.Join(p.mod, "target", "testdata", "pkg"))
	p.expectChange(t, "Go file linked from testdata", true, func() { fixture(t, p.mod, "other/other.go", "package other // v3\n") })
}

func TestCheckpointInputsSkipToolStateDirectories(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	skipped := []string{".worktree/w/a.txt", ".worktrees/w/a.txt", ".claude/a.txt", "docs.local/a.txt", "node_modules/a.js", "shared/node_modules/a.js", "shared/.git/index"}
	covered := []string{"testdata/docs.local/a.txt", "testdata/node_modules/a.js", "shared/docs.local/a.txt", "_fixtures/a.go", ".hidden/a.go", "shared/testdata/a.go"}
	for _, name := range append(skipped, covered...) {
		fixture(t, p.mod, name, "package a\n")
	}
	for _, name := range skipped {
		p.expectChange(t, name, false, func() { fixture(t, p.mod, name, "package a // v2\n") })
	}
	for _, name := range covered {
		p.expectChange(t, name, true, func() { fixture(t, p.mod, name, "package a // v2\n") })
	}
}

func TestCheckpointInputsSkipCachesBelowTheModuleOnly(t *testing.T) {
	p := newInputsProject(t)
	fixture(t, p.mod, ".cache/build/entry", "1")
	fixture(t, p.mod, "tmp/scratch.txt", "1")
	p.mustFingerprint(t) // Resolve the Go environment before changing it.
	p.env.GOCACHE = filepath.Join(p.mod, ".cache", "build")
	t.Setenv("TMPDIR", filepath.Join(p.mod, "tmp"))
	edit := func(name string) func() { return func() { fixture(t, p.mod, name, "2") } }
	if runtime.GOOS != "windows" {
		p.expectChange(t, "TMPDIR inside the module", false, edit("tmp/scratch.txt"))
	}
	p.expectChange(t, "GOCACHE inside the module", false, edit(".cache/build/entry"))
	p.expectChange(t, "next to GOCACHE", true, edit(".cache/other"))

	// A temporary directory that contains the project hides nothing.
	t.Setenv("TMPDIR", p.base)
	p.expectChange(t, "TMPDIR above the module", true, func() { fixture(t, p.mod, "shared/cases.txt", "x") })
	// Nor does one that contains the selected package.
	fixture(t, p.mod, "tmp/proj/proj.go", "package proj\n\nfunc Big(x int) bool { return x >= 10 }\n")
	t.Setenv("TMPDIR", filepath.Join(p.mod, "tmp"))
	p.cfg.Patterns = []string{"./tmp/proj"}
	p.expectChange(t, "selected package below TMPDIR", true, func() { fixture(t, p.mod, "tmp/proj/cases.txt", "1") })
}

func TestCheckpointInputOptionsNormalizeAndNameTheMismatch(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.base, "outside/more.txt", "x\n")
	outside := filepath.Join(p.base, "outside")
	base, baseMeta, err := p.fingerprint(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if baseMeta["fingerprint_version"] != "tmt-go-checkpoint-v5" {
		t.Errorf("fingerprint_version = %q", baseMeta["fingerprint_version"])
	}
	p.cfg.CheckpointInclude = []string{"../outside/more.txt", outside, "../outside/"}
	p.cfg.CheckpointExclude = []string{"./logs/x", "tmp", "tmp"}
	first, meta, err := p.fingerprint(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"checkpoint_include_hash", "checkpoint_exclude_hash"} {
		if meta[key] == "" || meta[key] == baseMeta[key] {
			t.Errorf("%s does not identify the option: %q", key, meta[key])
		}
	}
	p.cfg.CheckpointInclude = []string{outside, filepath.Join(outside, "more.txt")}
	p.cfg.CheckpointExclude = []string{"tmp", "logs/x"}
	if second := p.mustFingerprint(t); second != first || first == base {
		t.Errorf("equivalent options differ (%s, %s) or match the default (%s)", first, second, base)
	}
	p.cfg.CheckpointExclude = []string{"./tmp", "logs/x"}
	if p.mustFingerprint(t) == first {
		t.Error("./tmp and tmp select different files but share a fingerprint")
	}
}

func TestCheckpointInputOptionValidation(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.mod, "odd[1.txt", "literal\n")
	run := func(include, exclude []string, checkpoint string) error {
		cfg := p.cfg
		cfg.CheckpointInclude, cfg.CheckpointExclude, cfg.Checkpoint = include, exclude, checkpoint
		_, err := Run(t.Context(), cfg)
		return err
	}
	journal := filepath.Join(p.base, "run.jsonl")
	for _, tc := range []struct {
		name             string
		include, exclude []string
		want             string
	}{
		{"empty include", []string{" "}, nil, `invalid --checkpoint-include " ": path must not be empty`},
		{"missing include", []string{"missing"}, nil, `invalid --checkpoint-include "missing"`},
		{"include above the module", []string{".."}, nil, "contains a whole module or workspace root"},
		{"empty exclude", nil, []string{""}, `invalid --checkpoint-exclude "": pattern must not be empty`},
		{"malformed exclude", nil, []string{"a/[b"}, `invalid --checkpoint-exclude "a/[b": syntax error in pattern`},
	} {
		if err := run(tc.include, tc.exclude, journal); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if err := run([]string{"."}, []string{"odd[1.txt"}, journal); err != nil {
		t.Errorf("module root include and literal exclude: %v", err)
	}
	if err := run([]string{"missing"}, []string{"["}, ""); err != nil {
		t.Errorf("options without --checkpoint must be ignored: %v", err)
	}
}

func TestCheckpointSymlinkedTestdataAndPrefixDirs(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"testdata", "_fixtures", ".fixtures"} {
		t.Run(name, func(t *testing.T) {
			p := newInputsProject(t)
			realDir := filepath.Join(p.mod, "otherpkg")
			fixture(t, realDir, "golden.go", "package otherpkg\nvar V = 1\n")
			linkPath := filepath.Join(p.mod, "target", name)
			if err := os.Symlink(filepath.Join("..", "otherpkg"), linkPath); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			before := p.mustFingerprint(t)
			fixture(t, realDir, "golden.go", "package otherpkg\nvar V = 2\n")
			after := p.mustFingerprint(t)
			if before == after {
				t.Fatalf("symlinked %s did not detect change in linked .go fixture", name)
			}
		})
	}
}

func TestCheckpointExcludeTrailingSlashAndSiblingJournal(t *testing.T) {
	t.Parallel()
	p := newInputsProject(t)
	fixture(t, p.mod, "build/out.txt", "v1\n")
	p.cfg.CheckpointExclude = []string{"build/"}
	before := p.mustFingerprint(t)
	fixture(t, p.mod, "build/out.txt", "v2\n")
	if after := p.mustFingerprint(t); after != before {
		t.Fatal("trailing slash in --checkpoint-exclude build/ failed to exclude build/out.txt")
	}

	// A sibling shard checkpoint journal in the module root must not invalidate fingerprints.
	p.cfg.CheckpointExclude = nil
	sibling := filepath.Join(p.mod, ".tmt-shard-1.jsonl")
	fixture(t, p.mod, ".tmt-shard-1.jsonl", "{\"version\":1,\"fingerprint\":\"deadbeef\"}\n")
	fp1 := p.mustFingerprint(t)
	if err := os.WriteFile(sibling, []byte("{\"version\":1,\"fingerprint\":\"deadbeef\"}\n{\"key\":\"k1\",\"result\":{}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if fp2 := p.mustFingerprint(t); fp2 != fp1 {
		t.Fatal("append to sibling checkpoint journal in module root invalidated fingerprint")
	}
}
