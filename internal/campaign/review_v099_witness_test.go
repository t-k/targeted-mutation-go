package campaign

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

// S2: 利用者のgit設定で色付けやprefix変更がされていても、--sinceのハンク解析が黙って空にならないこと。
func TestReviewV099GitScopeIgnoresUserColorConfig(t *testing.T) {
	cases := map[string]string{
		"color.ui":        "'color.ui'='always'",
		"color.diff":      "'color.ui'='never' 'color.diff'='always'",
		"prefix-settings": "'color.ui'='always' 'diff.noprefix'='true' 'diff.mnemonicPrefix'='true' 'diff.relative'='true'",
	}
	for name, params := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/colored\n\ngo 1.26.0\n")
			fixture(t, dir, "a.go", "package colored\n\nfunc A() int {\n\treturn 1\n}\n")
			gitExec(t, dir, "init")
			gitExec(t, dir, "config", "user.email", "test@example.com")
			gitExec(t, dir, "config", "user.name", "Test")
			gitExec(t, dir, "add", ".")
			gitExec(t, dir, "commit", "--no-gpg-sign", "-m", "initial")
			fixture(t, dir, "a.go", "package colored\n\nfunc A() int {\n\treturn 2\n}\n")

			t.Setenv("GIT_CONFIG_PARAMETERS", params)
			scope, reverts, err := gitScope(context.Background(), dir, "HEAD", true)
			if err != nil {
				t.Fatalf("gitScope: %v", err)
			}
			path, _ := filepath.EvalSymlinks(filepath.Join(dir, "a.go"))
			if !scope.Contains(path, 4, 4) {
				t.Fatalf("changed line 4 must be in scope under %s, got %+v", params, scope)
			}
			if len(reverts) == 0 {
				t.Fatalf("expected --undo-changes reverts under %s", params)
			}
		})
	}
}

// S2: パッチにハンク見出しらしき行があるのに解析できなければ、黙って空にせずエラーにする。
func TestReviewV099ParseHunksRejectsUnparsedHeaders(t *testing.T) {
	colored := []byte("\x1b[1mdiff --git a/a.go b/a.go\x1b[m\n\x1b[36m@@ -2 +2 @@\x1b[m\n\x1b[31m-x\x1b[m\n\x1b[32m+y\x1b[m\n")
	if _, err := parseHunks("a.go", colored); err == nil || !strings.Contains(err.Error(), "a.go") {
		t.Fatalf("colored hunk header must be rejected with the file name, got %v", err)
	}
	plain := []byte("diff --git a/a.go b/a.go\n@@ -2 +2 @@ func\n-x\n+y\n@@ -9,0 +10,2 @@\n+a\n+b\n")
	matches, err := parseHunks("a.go", plain)
	if err != nil || len(matches) != 2 {
		t.Fatalf("plain hunks: got %d matches, err %v", len(matches), err)
	}
	modeOnly := []byte("diff --git a/a.go b/a.go\nold mode 100644\nnew mode 100755\n")
	if matches, err := parseHunks("a.go", modeOnly); err != nil || len(matches) != 0 {
		t.Fatalf("mode-only patch must yield no hunks without error, got %d, %v", len(matches), err)
	}
}

const reviewV099FixtureTest = `package policy_test

import (
	"os"
	"strconv"
	"strings"
	"testing"

	policy "example.org/mirror"
)

func readInts(t *testing.T, path string) []int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, line := range strings.Fields(string(raw)) {
		n, err := strconv.Atoi(line)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestLimitFromData(t *testing.T) {
	cases := append(readInts(t, "fixtures/bounds.txt"), readInts(t, "testdata/cases.txt")...)
	for _, n := range cases {
		if got, want := policy.Limit(n), n <= 10; got != want {
			t.Fatalf("Limit(%d) = %v, want %v", n, got, want)
		}
	}
}
`

// S7: testdata/だけを変えたパッケージでも、パッケージ直下のtestdata以外のfixtureが見え、weakened比較が行われること。
func TestReviewV099ChangedTestdataKeepsSiblingFixtures(t *testing.T) {
	for _, prodChange := range []bool{false, true} {
		t.Run("prod="+strconv.FormatBool(prodChange), func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/mirror\n\ngo 1.26.0\n")
			fixture(t, dir, "policy.go", "package policy\n\nfunc Limit(n int) bool {\n\treturn n <= 10\n}\n")
			fixture(t, dir, "integration/limit_test.go", reviewV099FixtureTest)
			fixture(t, dir, "integration/fixtures/bounds.txt", "20\n")
			fixture(t, dir, "integration/testdata/cases.txt", "10\n11\n")
			commitPRBase(t, dir)
			// 境界のケース11を消してテストを弱める。
			fixture(t, dir, "integration/testdata/cases.txt", "10\n")
			if prodChange {
				fixture(t, dir, "extra.go", "package policy\n\nfunc Extra() int { return 1 }\n")
			}
			report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"./..."}, Since: "HEAD", Jobs: 1})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			if report.Incomplete != 0 {
				t.Fatalf("unexpected incomplete report: %+v", report.Findings)
			}
			for _, f := range report.Findings {
				if f.Status == "weakened-test" {
					return
				}
			}
			t.Fatalf("expected weakened-test finding, got %+v", report.Findings)
		})
	}
}

// S7: 仮想ディレクトリはtestdata以外の項目を現行パッケージから再現し、testdata/だけREV版にする。
func TestReviewV099MirrorPackageDirExceptTestdata(t *testing.T) {
	pkg := t.TempDir()
	fixture(t, pkg, "fixtures/bounds.txt", "20\n")
	fixture(t, pkg, "golden.txt", "g\n")
	fixture(t, pkg, "testdata/cases.txt", "current\n")
	dest := t.TempDir()
	notes, err := mirrorPackageDir(pkg, dest)
	if err != nil {
		t.Fatalf("mirrorPackageDir: %v (notes %v)", err, notes)
	}
	for name, want := range map[string]string{"fixtures/bounds.txt": "20\n", "golden.txt": "g\n"} {
		data, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(name)))
		if err != nil || string(data) != want {
			t.Fatalf("%s: got %q, %v", name, data, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dest, "testdata")); !os.IsNotExist(err) {
		t.Fatalf("current testdata must not be mirrored, got %v", err)
	}
}

// testdataの復元はsmudgeフィルタを適用し、仮想ディレクトリ内に収まるシンボリックリンクだけ再現し、復元できないものを記録する。
func TestReviewV099RestoreTestdataFiltersAndSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell smudge filter and symlinks are not portable to Windows")
	}
	dir := t.TempDir()
	fixture(t, dir, "pkg/testdata/upper.txt", "hello\n")
	fixture(t, dir, "pkg/testdata/pointer.bin", "version https://git-lfs.github.com/spec/v1\noid sha256:0000000000000000000000000000000000000000000000000000000000000000\nsize 3\n")
	fixture(t, dir, ".gitattributes", "*.txt filter=upper\n")
	if err := os.Symlink("upper.txt", filepath.Join(dir, "pkg", "testdata", "inside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../outside", filepath.Join(dir, "pkg", "testdata", "escape")); err != nil {
		t.Fatal(err)
	}
	commitPRBase(t, dir)
	runPRGit(t, dir, "config", "filter.upper.smudge", "tr a-z A-Z")
	runPRGit(t, dir, "config", "filter.upper.clean", "cat")

	dest := t.TempDir()
	root, _ := filepath.EvalSymlinks(dir)
	restored, notes, err := restorePreviousTestdata(t.Context(), dir, "HEAD", filepath.Join(root, "pkg"), dest)
	if err != nil || !restored {
		t.Fatalf("restorePreviousTestdata: %v, %v", restored, err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "testdata", "upper.txt"))
	if err != nil || string(data) != "HELLO\n" {
		t.Fatalf("smudge filter not applied: %q, %v", data, err)
	}
	link, err := os.Readlink(filepath.Join(dest, "testdata", "inside"))
	if err != nil || link != "upper.txt" {
		t.Fatalf("inside symlink not restored: %q, %v", link, err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "testdata", "escape")); !os.IsNotExist(err) {
		t.Fatalf("escaping symlink must not be restored: %v", err)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "escape") || !strings.Contains(joined, "pointer.bin") {
		t.Fatalf("notes must mention escaping symlink and LFS pointer, got %q", joined)
	}
}

// S8: source witnessが合成入力で呼ぶ関数は、呼び出し先まで副作用がないと分かる場合だけ対象にする。
func TestReviewV099SourceWitnessCallPurity(t *testing.T) {
	const edited = "days > 30"
	cases := []struct {
		name   string
		body   string            // 編集ファイル内の関数本体（editedを含む）
		header string            // 編集ファイルのimport等
		others map[string]string // 同じパッケージの別ファイル
		wantOK bool
	}{
		{name: "helper_removes_files_in_other_file", body: `if days > 30 { return 0 }; return removeOlderThan("/var/app/cache", days)`,
			others: map[string]string{"fs.go": "package side\nimport \"os\"\nfunc removeOlderThan(dir string, days int) int { _ = os.RemoveAll(dir); return days }\n"}},
		{name: "helper_transitively_impure", body: `if days > 30 { return 0 }; return outer(days)`,
			others: map[string]string{"a.go": "package side\nfunc outer(d int) int { return inner(d) }\n", "b.go": "package side\nimport \"log\"\nfunc inner(d int) int { log.Fatal(d); return d }\n"}},
		{name: "helper_mutates_global", body: `if days > 30 { return 0 }; return bump(days)`,
			others: map[string]string{"a.go": "package side\nvar total int\nfunc bump(d int) int { total += d; return total }\n"}},
		{name: "fmt_println", header: "import \"fmt\"\n", body: `if days > 30 { fmt.Println(days) }; return days`},
		{name: "method_call", header: "import \"strings\"\n", body: `var b strings.Builder; b.WriteString("x"); if days > 30 { return 0 }; return days`},
		{name: "func_variable", body: `if days > 30 { return hook(days) }; return days`,
			others: map[string]string{"a.go": "package side\nimport \"os\"\nvar hook = func(d int) int { os.Exit(d); return d }\n"}},
		{name: "builtin_println", body: `if days > 30 { println(days) }; return days`},
		{name: "shadowed_builtin_min", body: `if days > 30 { return min(days, 1) }; return days`,
			others: map[string]string{"a.go": "package side\nimport \"os\"\nfunc min(a, b int) int { os.Exit(1); return a }\n"}},
		{name: "filepath_abs_touches_fs", header: "import \"path/filepath\"\n", body: `p, _ := filepath.Abs("x"); if days > 30 { return len(p) }; return days`},
		{name: "pure_builtins_and_allowlist", header: "import (\n\t\"math\"\n\t\"strings\"\n\t\"path/filepath\"\n)\n",
			body: `s := strings.Repeat("a", 2); _ = filepath.Base(s); f := math.Abs(float64(days)); if days > 30 { return len(s) + int(f) + min(days, 3) }; return days`, wantOK: true},
		{name: "pure_same_package_helper", body: `if days > 30 { return clamp(days) }; return days`,
			others: map[string]string{"a.go": "package side\ntype Days int\nfunc clamp(d int) int { if d > 90 { return clamp(d - 1) }; return int(Days(d)) }\n"}, wantOK: true},
		{name: "local_closure", body: `f := func(n int) int { return n * 2 }; if days > 30 { return f(days) }; return days`},
		{name: "immediate_func_lit", body: `if days > 30 { return func() int { return days * 2 }() }; return days`, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, src := range tc.others {
				fixture(t, dir, name, src)
			}
			// 別パッケージ名のファイルとテストファイルは無視される。
			fixture(t, dir, "z_test.go", "package side\nimport \"os\"\nfunc testOnly(d int) int { os.Exit(d); return d }\n")
			source := "package side\n" + tc.header + "func Purge(days int) int { " + tc.body + " }\n"
			fixture(t, dir, "cleanup.go", source)
			start := strings.Index(source, edited)
			job := sourceJob{source: []byte(source), edit: &target.Edit{File: filepath.Join(dir, "cleanup.go"), Start: start, End: start + len(edited), Before: edited, After: "days >= 30"}}
			calls := sourceWitnessCalls(job)
			if (len(calls) > 0) != tc.wantOK {
				t.Fatalf("calls = %v, wantOK = %t", calls, tc.wantOK)
			}
		})
	}
}

// S8: 変異後のコードも同じ純粋性判定を満たさなければ対象にしない。
func TestReviewV099SourceWitnessChecksMutatedBody(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "fs.go", "package side\nimport \"os\"\nfunc wipe(d int) int { _ = os.RemoveAll(\"/x\"); return d }\n")
	source := "package side\nfunc F(x int) int { return x * 2 / 3 }\n"
	start := strings.Index(source, "x * 2 / 3")
	job := sourceJob{source: []byte(source), edit: &target.Edit{File: filepath.Join(dir, "f.go"), Start: start, End: start + len("x * 2 / 3"), Before: "x * 2 / 3", After: "wipe(x) * 2 / 3"}}
	if calls := sourceWitnessCalls(job); len(calls) != 0 {
		t.Fatalf("mutated body calls an impure helper, got calls %v", calls)
	}
}

// S8: 許可リストの関数に渡す関数値も純粋性判定の対象にする。
func TestReviewV099SourceWitnessFunctionValues(t *testing.T) {
	cases := []struct {
		name, header, body string
		others             map[string]string
		wantOK             bool
	}{
		{name: "impure_helper_as_value", header: "import \"strings\"\n", body: `if days > 30 { return len(strings.Map(wipe, "ab")) }; return days`,
			others: map[string]string{"a.go": "package side\nimport \"os\"\nfunc wipe(r rune) rune { _ = os.RemoveAll(\"/x\"); return r }\n"}},
		{name: "foreign_package_value", header: "import (\n\t\"strings\"\n\t\"time\"\n)\n", body: `_ = time.Now; if days > 30 { return len(strings.TrimSpace("a")) }; return days`},
		{name: "pure_value", header: "import (\n\t\"strings\"\n\t\"unicode\"\n)\n", body: `if days > 30 { return len(strings.FieldsFunc("a b", unicode.IsSpace)) + len(strings.Map(keep, "x")) }; return days`,
			others: map[string]string{"a.go": "package side\nfunc keep(r rune) rune { return r }\n"}, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, src := range tc.others {
				fixture(t, dir, name, src)
			}
			source := "package side\n" + tc.header + "func Purge(days int) int { " + tc.body + " }\n"
			start := strings.Index(source, "days > 30")
			job := sourceJob{source: []byte(source), edit: &target.Edit{File: filepath.Join(dir, "cleanup.go"), Start: start, End: start + len("days > 30"), Before: "days > 30", After: "days >= 30"}}
			if calls := sourceWitnessCalls(job); (len(calls) > 0) != tc.wantOK {
				t.Fatalf("calls = %v, wantOK = %t", calls, tc.wantOK)
			}
		})
	}
}

func writeReviewV099ExternalWitnessFixture(t *testing.T, shadow bool) string {
	t.Helper()
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/extwitness\n\ngo 1.26.0\n")
	fixture(t, dir, "internal/ingest/policy.go", "package ingest\n\nfunc WithinBatchLimit(records int) bool {\n\treturn records <= 100\n}\n")
	fixture(t, dir, "integration/policy_test.go", `package integration

import (
	"testing"

	ing "example.org/extwitness/internal/ingest"
)

func TestBatch(t *testing.T) {
	if !ing.WithinBatchLimit(100) || ing.WithinBatchLimit(120) {
		t.Fatal("limit mismatch")
	}
}
`)
	if shadow {
		// 外部テストパッケージのパッケージ変数がimport名と衝突するので、ingest.X(...)を貼るとコンパイルできない。
		fixture(t, dir, "integration/fixture_test.go", "package integration\n\nvar ingest = struct{}{}\n")
	}
	return dir
}

// external witnessの整形結果は外部パッケージでビルド・実行して確かめ、確かめられなければ内部版に戻す。
func TestReviewV099ExternalWitnessIsVerifiedOrReverted(t *testing.T) {
	for _, shadow := range []bool{true, false} {
		t.Run("shadow="+strconv.FormatBool(shadow), func(t *testing.T) {
			dir := writeReviewV099ExternalWitnessFixture(t, shadow)
			report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"./..."}, Jobs: 1, Full: true, VerifyWitnesses: true})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			var probeVerified, sourceVerified int
			for _, f := range report.Findings {
				if w := f.Witness; w != nil && w.Verified {
					probeVerified++
					if qualified := strings.HasPrefix(w.Call, "ingest."); qualified == shadow {
						t.Fatalf("probe witness call %q (shadow=%t): code %s", w.Call, shadow, w.Code)
					}
				}
				if w := f.SourceWitness; w != nil && w.Verified {
					sourceVerified++
					if qualified := strings.HasPrefix(w.Call, "ingest."); qualified == shadow {
						t.Fatalf("source witness call %q (shadow=%t): code %s", w.Call, shadow, w.Code)
					}
				}
			}
			if probeVerified == 0 || sourceVerified == 0 {
				t.Fatalf("expected verified probe and source witnesses, got %d/%d in %+v", probeVerified, sourceVerified, report.Findings)
			}
		})
	}
}

// 最初に値が食い違った呼び出しの検証に失敗しても次を試し、エラーなら打ち切り、試行には上限がある。
func TestReviewV099FirstVerifiedSourceWitness(t *testing.T) {
	calls := []string{"F(0)", "F(1)", "F(2)", "F(3)", "F(4)", "F(5)", "F(6)"}
	before := []string{"0", "1", "2", "3", "4", "5", "6"}
	after := []string{"0", "9", "9", "9", "9", "9", "9"}
	var tried []string
	failUntil := func(ok string) func(SourceWitness) (*SourceWitness, error) {
		return func(w SourceWitness) (*SourceWitness, error) {
			tried = append(tried, w.Call)
			if w.Call == ok {
				w.Verified = true
				return &w, nil
			}
			return nil, nil
		}
	}
	got, err := firstVerifiedSourceWitness(calls, before, after, failUntil("F(2)"))
	if err != nil || got == nil || got.Call != "F(2)" || !slices.Equal(tried, []string{"F(1)", "F(2)"}) {
		t.Fatalf("got %+v, %v, tried %v", got, err, tried)
	}
	tried = nil
	got, err = firstVerifiedSourceWitness(calls, before, after, failUntil("F(6)"))
	if err != nil || got != nil || len(tried) != maxSourceWitnessVerifications {
		t.Fatalf("attempt budget not enforced: got %+v, %v, tried %v", got, err, tried)
	}
	tried = nil
	boom := errors.New("boom")
	_, err = firstVerifiedSourceWitness(calls, before, after, func(w SourceWitness) (*SourceWitness, error) {
		tried = append(tried, w.Call)
		return nil, boom
	})
	if !errors.Is(err, boom) || len(tried) != 1 {
		t.Fatalf("error must stop the search: %v, tried %v", err, tried)
	}
}

// witness検証のエラーは未処理のジョブにだけ追記し、Incompleteは影響件数だけ増やす。
func TestReviewV099WitnessGroupErrorOnlyMarksPendingJobs(t *testing.T) {
	report := &Report{Findings: []Finding{
		{ID: "a", Detail: "existing note"},
		{ID: "b", Witness: &Witness{Verified: true}},
		{ID: "c"},
	}}
	jobs := []witnessJob{{index: 0}, {index: 1}, {index: 2}}
	markWitnessGroupError(report, jobs, map[int]bool{1: true}, errors.New("context canceled"))
	if got := report.Findings[0].Detail; got != "existing note; witness verification: context canceled" {
		t.Fatalf("detail must be appended, got %q", got)
	}
	if got := report.Findings[1].Detail; got != "" {
		t.Fatalf("verified job must keep its detail, got %q", got)
	}
	if got := report.Findings[2].Detail; got != "witness verification: context canceled" {
		t.Fatalf("pending job must get the error, got %q", got)
	}
	if report.Incomplete != 2 {
		t.Fatalf("Incomplete = %d, want 2", report.Incomplete)
	}
	f := Finding{Detail: "kept"}
	appendFindingDetail(&f, "source witness verification: boom")
	if f.Detail != "kept; source witness verification: boom" {
		t.Fatalf("source witness detail must be appended, got %q", f.Detail)
	}
}

// --suggest-assertionsの試行を打ち切ったら、その旨をDetailに残す。
func TestReviewV099SuggestAssertionsRecordsTruncation(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/suggest\n\ngo 1.26.0\n")
	fixture(t, dir, "limit.go", "package suggest\n\nfunc Limit(n int) bool {\n\treturn n <= 10\n}\n")
	var b strings.Builder
	b.WriteString("package suggest\n\nimport (\n\t\"strconv\"\n\t\"testing\"\n)\n\nfunc TestMany(t *testing.T) {\n\tfor i := range 40 {\n\t\tt.Run(strconv.Itoa(i), func(t *testing.T) { _ = Limit(10) })\n\t}\n}\n")
	fixture(t, dir, "limit_test.go", b.String())
	report, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"./..."}, Jobs: 1, SuggestAssertions: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, f := range report.Findings {
		if f.Status == "assertion-gap" {
			if !strings.Contains(f.Detail, "assertion suggestions incomplete") || len(f.Tests) == 0 {
				t.Fatalf("expected truncation note and suggested tests, got detail %q tests %v", f.Detail, f.Tests)
			}
			return
		}
	}
	t.Fatalf("expected an assertion-gap finding, got %+v", report.Findings)
}

func TestReviewV099SuggestionBudgetExceedsSingleRun(t *testing.T) {
	for _, timeout := range []time.Duration{time.Second, 10 * time.Second, 5 * time.Minute} {
		if got := suggestionBudget(timeout); got <= timeout {
			t.Fatalf("suggestionBudget(%v) = %v, must exceed one run", timeout, got)
		}
	}
}

// Round↔Ceilのhalf-step注釈は、オペランドが非負整数由来と構文から確かめられる場合だけ付ける。
func TestReviewV099HalfStepRoundingRequiresNonNegativeInteger(t *testing.T) {
	cases := []struct {
		name, decl, expr string
		want             bool
	}{
		{"float_param", "price float64", "price * 0.5", false},
		{"signed_int_conversion", "n int", "float64(n) * 0.5", false},
		{"signed_int_division", "n int", "float64(n) / 2", false},
		{"unsigned_param", "n uint", "float64(n) * 0.5", true},
		{"unsigned_param_division", "n uint32", "float64(n) / 2", true},
		{"len_call", "s string", "0.5 * float64(len(s))", true},
		{"unsigned_conversion", "n int", "float64(uint(n)) * 0.5", true},
		{"local_unsigned_var", "n int", "func() float64 { var u uint8 = 3; return float64(u) * 0.5 }()", false},
		{"shadowed_float64", "n uint", "float64(n) * 0.5", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := "package p\n\nimport \"math\"\n\nfunc F(" + tc.decl + ") float64 {\n\treturn math.Round(" + tc.expr + ")\n}\n"
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "p.go", src, 0)
			if err != nil {
				t.Fatal(err)
			}
			reason, _ := detectHalfStepRounding(fset, file, []byte(src), Finding{Line: 6, Mutation: "Ceil", Rule: "rounding-mode"})
			if (reason != "") != tc.want {
				t.Fatalf("reason = %q, want annotation %t", reason, tc.want)
			}
		})
	}
}

// S8のPICT: 呼び出しの種類×置き場所×元/変異×呼び出し先の純粋性。
func TestReviewV099SourceWitnessPurityPICT(t *testing.T) {
	data, err := os.ReadFile("../../verification/pict/review-v099-witness-purity.tsv")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range strings.Split(strings.TrimSpace(string(data)), "\n")[1:] {
		fields := strings.Split(strings.TrimSuffix(row, "\r"), "\t")
		kind, location, version, calleePurity := fields[0], fields[1], fields[2], fields[3]
		t.Run(strings.Join(fields, "/"), func(t *testing.T) {
			dir := t.TempDir()
			snippets := map[string][2]string{ // 文, その文に要るimport
				"builtin_pure":    {`_ = len("ab")`, ""},
				"builtin_impure":  {`println(1)`, ""},
				"allowlisted_pkg": {`_ = strings.ToUpper("a")`, "import \"strings\"\n"},
				"foreign_pkg":     {`_ = fmt.Sprint(1)`, "import \"fmt\"\n"},
				"same_pkg_func":   {`_ = leaf(1)`, ""},
				"method":          {`var b strings.Builder; b.WriteString("x")`, "import \"strings\"\n"},
				"func_value":      {`_ = hook(1)`, ""},
			}
			stmt, imports := snippets[kind][0], snippets[kind][1]
			switch calleePurity {
			case "pure":
				fixture(t, dir, "leaf.go", "package side\nfunc leaf(n int) int { return n + 1 }\n")
			case "impure":
				fixture(t, dir, "leaf.go", "package side\nvar sink int\nfunc leaf(n int) int { sink = n; return n }\n")
			}
			fixture(t, dir, "hook.go", "package side\nvar hook = func(n int) int { return n }\n")
			body, after := stmt+"; ", "x / 3 * 2"
			switch location {
			case "other_file":
				fixture(t, dir, "h1.go", "package side\n"+imports+"func helper1(n int) int { "+stmt+"; return n }\n")
				body = "_ = helper1(x); "
			case "transitive":
				fixture(t, dir, "h1.go", "package side\nfunc helper1(n int) int { return helper2(n) }\n")
				fixture(t, dir, "h2.go", "package side\n"+imports+"func helper2(n int) int { "+stmt+"; return n }\n")
				body = "_ = helper1(x); "
			}
			editedImports := ""
			if location == "edited_file" {
				editedImports = imports
			}
			if version == "mutated" {
				body, after = "", "func() int { "+stmt+"; return x / 3 * 2 }()"
			}
			source := "package side\n" + editedImports + "func F(x int) int { " + body + "return x * 2 / 3 }\n"
			start := strings.Index(source, "x * 2 / 3")
			job := sourceJob{source: []byte(source), edit: &target.Edit{File: filepath.Join(dir, "f.go"), Start: start, End: start + len("x * 2 / 3"), Before: "x * 2 / 3", After: after}}
			wantOK := kind == "builtin_pure" || kind == "allowlisted_pkg" || kind == "same_pkg_func" && calleePurity == "pure"
			if calls := sourceWitnessCalls(job); (len(calls) > 0) != wantOK {
				t.Fatalf("calls = %d, wantOK = %t\n%s\nafter: %s", len(calls), wantOK, source, after)
			}
		})
	}
}

// 復元できなかったtestdataの項目は、前回テストの失敗詳細に上限付きで載る。
func TestReviewV099AppendVirtualDirNotes(t *testing.T) {
	if got := appendVirtualDirNotes("detail", nil); got != "detail" {
		t.Fatalf("no notes must keep detail, got %q", got)
	}
	var notes []string
	for i := range 10 {
		notes = append(notes, "entry"+strconv.Itoa(i))
	}
	got := appendVirtualDirNotes("detail", notes)
	if !strings.Contains(got, "not reproduced in the previous-test directory:") || !strings.Contains(got, "entry7") || strings.Contains(got, "entry8") || !strings.Contains(got, "... and 2 more") {
		t.Fatalf("unexpected notes rendering: %q", got)
	}
}

// Codex round 1 (witness): an allowlisted function that calls back must get a
// callback whose body can be inspected.
func TestReviewV099SourceWitnessCallbackMustBeInspectable(t *testing.T) {
	cases := []struct {
		name, header, body string
		others             map[string]string
		wantOK             bool
	}{
		{name: "package_func_variable", header: "import \"strings\"\n", body: `if days > 30 { return len(strings.Map(mapper, "ab")) }; return days`,
			others: map[string]string{"a.go": "package side\nimport \"os\"\nvar mapper = func(r rune) rune { _ = os.RemoveAll(\"/x\"); return r }\n"}},
		{name: "struct_field", header: "import \"strings\"\n", body: `if days > 30 { return strings.IndexFunc("ab", hooks.match) }; return days`,
			others: map[string]string{"a.go": "package side\nvar hooks struct{ match func(rune) bool }\n"}},
		{name: "parameter_of_helper", header: "import \"strings\"\n", body: `if days > 30 { return apply(nil) }; return days`,
			others: map[string]string{"a.go": "package side\nimport \"strings\"\nfunc apply(f func(rune) bool) int { return strings.IndexFunc(\"ab\", f) }\n"}},
		{name: "literal_and_declared", header: "import \"strings\"\n", body: `if days > 30 { return strings.IndexFunc("ab", func(r rune) bool { return r == 'b' }) + len(strings.Map(keep, "x")) }; return days`,
			others: map[string]string{"a.go": "package side\nfunc keep(r rune) rune { return r }\n"}, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewV099WitnessEligible(t, tc.header, tc.body, tc.others); got != tc.wantOK {
				t.Fatalf("eligible = %t, want %t", got, tc.wantOK)
			}
		})
	}
}

// Codex round 1 (witness): writes through a local name are private only when
// the local owns its storage.
func TestReviewV099SourceWitnessLocalAliasWrites(t *testing.T) {
	shared := map[string]string{"a.go": "package side\nvar shared = []int{1, 2, 3}\nvar table = map[int]int{}\ntype box struct{ buf []int }\n"}
	cases := []struct {
		name, body string
		wantOK     bool
	}{
		{"clear_alias", `buf := shared; clear(buf); if days > 30 { return 0 }; return days`, false},
		{"index_write_alias", `buf := shared; buf[0] = days; if days > 30 { return 0 }; return days`, false},
		{"append_alias", `buf := shared[:0]; buf = append(buf, days); if days > 30 { return 0 }; return len(buf)`, false},
		{"copy_into_global", `copy(shared, []int{days}); if days > 30 { return 0 }; return days`, false},
		{"delete_alias", `m := table; delete(m, days); if days > 30 { return 0 }; return days`, false},
		{"reassigned_to_alias", `buf := make([]int, 3); buf = shared; buf[0] = days; if days > 30 { return 0 }; return days`, false},
		{"nested_storage", `b := box{buf: shared}; b.buf[0] = days; if days > 30 { return 0 }; return days`, false},
		{"pointer_alias", `p := &shared; (*p)[0] = days; if days > 30 { return 0 }; return days`, false},
		{"fresh_make", `buf := make([]int, 3); buf[0] = days; buf = append(buf, 1); clear(buf); if days > 30 { return 0 }; return len(buf)`, true},
		{"fresh_var_and_literal", `var out []int; out = append(out, days); m := map[int]int{}; m[days] = 1; delete(m, 0); b := box{}; b.buf = out; if days > 30 { return 0 }; return len(out) + len(m)`, true},
		{"append_to_literal", `out := append([]int{}, days); if days > 30 { return 0 }; return len(out)`, true},
		{"rebinding_scalar", `n := days; n++; n = n * 2; if days > 30 { return 0 }; return n`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewV099WitnessEligible(t, "", tc.body, shared); got != tc.wantOK {
				t.Fatalf("eligible = %t, want %t", got, tc.wantOK)
			}
		})
	}
	t.Run("redeclared_make", func(t *testing.T) {
		others := map[string]string{"a.go": "package side\nvar shared = []int{1}\nfunc make(_ any, _ int) []int { return shared }\n"}
		if reviewV099WitnessEligible(t, "", `buf := make([]int, 3); buf[0] = days; if days > 30 { return 0 }; return days`, others) {
			t.Fatal("a package that redeclares make must not be eligible")
		}
	})
}

func reviewV099WitnessEligible(t *testing.T, header, body string, others map[string]string) bool {
	t.Helper()
	dir := t.TempDir()
	for name, src := range others {
		fixture(t, dir, name, src)
	}
	source := "package side\n" + header + "func Purge(days int) int { " + body + " }\n"
	fixture(t, dir, "cleanup.go", source)
	start := strings.Index(source, "days > 30")
	job := sourceJob{source: []byte(source), edit: &target.Edit{File: filepath.Join(dir, "cleanup.go"), Start: start, End: start + len("days > 30"), Before: "days > 30", After: "days >= 30"}}
	return len(sourceWitnessCalls(job)) > 0
}

// Codex round 1 (witness): predeclared names redeclared in another file of the
// package, or a dot import, void the half-step proof.
func TestReviewV099HalfStepRejectsRedeclaredNames(t *testing.T) {
	cases := []struct {
		name, imports, other string
		want                 bool
	}{
		{"plain", "import \"math\"\n", "package p\n\nfunc helper() int { return 1 }\n", true},
		{"len_redeclared", "import \"math\"\n", "package p\n\nfunc len(string) int { return -3 }\n", false},
		{"float64_redeclared", "import \"math\"\n", "package p\n\ntype float64 = float32\n", false},
		{"other_package_file", "import \"math\"\n", "package q\n\nfunc len(string) int { return -3 }\n", true},
		{"unparsable_sibling", "import \"math\"\n", "package p\n\nfunc {\n", false},
		{"dot_import", "import (\n\t\"math\"\n\t. \"strings\"\n)\n\nvar _ = ToUpper\n", "package p\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "other.go", tc.other)
			src := "package p\n\n" + tc.imports + "\nfunc F(s string) float64 {\n\treturn math.Round(0.5 * float64(len(s)))\n}\n"
			line := strings.Count(src[:strings.Index(src, "math.Round")], "\n") + 1
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, filepath.Join(dir, "p.go"), src, 0)
			if err != nil {
				t.Fatal(err)
			}
			reason, _ := detectHalfStepRounding(fset, file, []byte(src), Finding{Line: line, Mutation: "Ceil", Rule: "rounding-mode"})
			if (reason != "") != tc.want {
				t.Fatalf("reason = %q, want annotation %t", reason, tc.want)
			}
		})
	}
}

// Codex round 1 (witness): a raw ESC byte inside changed source is legitimate.
func TestReviewV099ParseHunksAllowsEscapeInSourceLines(t *testing.T) {
	patch := []byte("diff --git a/a.go b/a.go\n@@ -2 +2 @@ func f() {\n-const reset = \"x\"\n+const reset = `\x1b[0m`\n")
	matches, err := parseHunks("a.go", patch)
	if err != nil || len(matches) != 1 {
		t.Fatalf("ESC inside an added line must parse: %d matches, %v", len(matches), err)
	}
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.org/esc\n\ngo 1.26.0\n")
	fixture(t, dir, "a.go", "package esc\n\nconst reset = \"x\"\n")
	commitPRBase(t, dir)
	fixture(t, dir, "a.go", "package esc\n\nconst reset = `\x1b[0m`\n")
	scope, _, err := gitScope(t.Context(), dir, "HEAD", false)
	if err != nil || len(scope) != 1 {
		t.Fatalf("gitScope with ESC in source: %v, %v", scope, err)
	}
}

// Codex round 1 (witness): a symlink target that is not in clean form can
// leave the directory through a mirrored sibling symlink.
func TestReviewV099SymlinkTargetsMustBeClean(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "scratch", "pkg")
	link := filepath.Join(root, "testdata", "l")
	for target, want := range map[string]bool{
		"upper.txt":          true,
		"sub/file":           true,
		"../sibling/file":    true,
		"../sibling/../../x": false, // lexically inside, physically outside via the mirror
		"./upper.txt":        false,
		"sub/../upper.txt":   false,
		"../../outside":      false,
		"/etc/passwd":        false,
		"":                   false,
	} {
		if got := symlinkStaysInside(root, link, target); got != want {
			t.Errorf("symlinkStaysInside(%q) = %t, want %t", target, got, want)
		}
	}
}

// Codex round 1 (witness): a fixture whose only change is a symlink retarget
// still counts as changed testdata.
func TestReviewV099SymlinkOnlyTestdataChangeIsDetected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks are not portable to Windows")
	}
	dir := t.TempDir()
	fixture(t, dir, "pkg/testdata/a.txt", "a\n")
	fixture(t, dir, "pkg/testdata/b.txt", "b\n")
	link := filepath.Join(dir, "pkg", "testdata", "current")
	if err := os.Symlink("a.txt", link); err != nil {
		t.Fatal(err)
	}
	commitPRBase(t, dir)
	if files, err := previousTestdataFiles(t.Context(), dir, "HEAD"); err != nil || len(files) != 0 {
		t.Fatalf("unchanged tree: %v, %v", files, err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b.txt", link); err != nil {
		t.Fatal(err)
	}
	files, err := previousTestdataFiles(t.Context(), dir, "HEAD")
	if err != nil || len(files) != 1 || filepath.Base(files[0].Path) != "current" || files[0].Data != nil {
		t.Fatalf("symlink retarget must be reported without content: %+v, %v", files, err)
	}
	// Test files never follow or report symlinks.
	if err := os.Symlink("a.txt", filepath.Join(dir, "pkg", "link_test.go")); err != nil {
		t.Fatal(err)
	}
	runPRGit(t, dir, "add", "-A")
	if tests, err := previousTestFiles(t.Context(), dir, "HEAD"); err != nil || len(tests) != 0 {
		t.Fatalf("symlinked test file must be ignored: %+v, %v", tests, err)
	}
}

// Codex round 1 (witness): fixtures are filtered by the base revision's
// attributes, not by the working tree's.
func TestReviewV099RestoreUsesBaseRevisionAttributes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell smudge filter is not portable to Windows")
	}
	dir := t.TempDir()
	fixture(t, dir, "pkg/testdata/upper.txt", "hello\n")
	fixture(t, dir, ".gitattributes", "*.txt filter=upper\n")
	commitPRBase(t, dir)
	runPRGit(t, dir, "config", "filter.upper.smudge", "tr a-z A-Z")
	runPRGit(t, dir, "config", "filter.upper.clean", "cat")
	fixture(t, dir, ".gitattributes", "# filter removed in the working tree\n")
	dest := t.TempDir()
	root, _ := filepath.EvalSymlinks(dir)
	if _, _, err := restorePreviousTestdata(t.Context(), dir, "HEAD", filepath.Join(root, "pkg"), dest); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "testdata", "upper.txt"))
	if err != nil || string(data) != "HELLO\n" {
		t.Fatalf("base revision's filter not applied: %q, %v", data, err)
	}
}

// Astra review: only an unsupported --attr-source falls back to the working
// tree's attributes; a failing base-revision filter is reported.
func TestReviewV099FilterFailureDoesNotFallBackToWorktreeAttributes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell filters are not portable to Windows")
	}
	if !gitRejectsAttrSource(errors.New("git --attr-source=abc: exit status 129: unknown option: --attr-source=abc")) ||
		gitRejectsAttrSource(errors.New("git --attr-source=abc: exit status 128: fatal: external filter 'false' failed")) {
		t.Fatal("fallback must be limited to the unsupported-option diagnostic")
	}
	dir := t.TempDir()
	fixture(t, dir, "pkg/testdata/upper.txt", "hello\n")
	fixture(t, dir, ".gitattributes", "*.txt filter=broken\n")
	commitPRBase(t, dir)
	runPRGit(t, dir, "config", "filter.broken.smudge", "false")
	runPRGit(t, dir, "config", "filter.broken.clean", "cat")
	runPRGit(t, dir, "config", "filter.broken.required", "true")
	fixture(t, dir, ".gitattributes", "# filter removed in the working tree\n")
	dest := t.TempDir()
	root, _ := filepath.EvalSymlinks(dir)
	_, notes, err := restorePreviousTestdata(t.Context(), dir, "HEAD", filepath.Join(root, "pkg"), dest)
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(dest, "testdata", "upper.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("fixture restored with the wrong attributes: %v", statErr)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "checkout filter failed") {
		t.Fatalf("filter failure must be noted: %q", notes)
	}
}

// Astra review: an untracked symlink under testdata is a fixture change.
func TestReviewV099UntrackedTestdataSymlinkIsDetected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks are not portable to Windows")
	}
	dir := t.TempDir()
	fixture(t, dir, "pkg/testdata/a.txt", "a\n")
	commitPRBase(t, dir)
	if err := os.Symlink("a.txt", filepath.Join(dir, "pkg", "testdata", "new")); err != nil {
		t.Fatal(err)
	}
	files, err := previousTestdataFiles(t.Context(), dir, "HEAD")
	if err != nil || len(files) != 1 || filepath.Base(files[0].Path) != "new" || files[0].Data != nil {
		t.Fatalf("untracked fixture symlink must be reported: %+v, %v", files, err)
	}
	if err := os.Symlink("a.txt", filepath.Join(dir, "pkg", "new_test.go")); err != nil {
		t.Fatal(err)
	}
	if tests, err := previousTestFiles(t.Context(), dir, "HEAD"); err != nil || len(tests) != 0 {
		t.Fatalf("untracked symlinked test source must be ignored: %+v, %v", tests, err)
	}
}

// Astra review: copying a package that contains the destination must not
// descend into the destination.
func TestReviewV099CopyTreeSkipsItsOwnDestination(t *testing.T) {
	src := t.TempDir()
	fixture(t, src, "tmp/keep.txt", "k\n")
	dest := filepath.Join(src, "tmp", "scratch", "mirror")
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := copyTree(filepath.Join(src, "tmp"), filepath.Join(dest, "tmp"), dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "tmp", "keep.txt")); err != nil {
		t.Fatalf("sibling content must still be copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "tmp", "scratch", "mirror")); !os.IsNotExist(err) {
		t.Fatalf("destination copied into itself: %v", err)
	}
}

// Gemini review: allowlisted packages contain functions that write into the
// slice they are given.
func TestReviewV099SourceWitnessRejectsSliceWritingStdlib(t *testing.T) {
	others := map[string]string{"a.go": "package side\nvar shared = make([]byte, 8)\n"}
	cases := []struct {
		name, header, body string
		wantOK             bool
	}{
		{"utf8_encode_rune", "import \"unicode/utf8\"\n", `utf8.EncodeRune(shared, rune(days)); if days > 30 { return 0 }; return days`, false},
		{"utf8_append_rune", "import \"unicode/utf8\"\n", `_ = utf8.AppendRune(shared[:0], rune(days)); if days > 30 { return 0 }; return days`, false},
		{"strconv_append_int", "import \"strconv\"\n", `_ = strconv.AppendInt(shared[:0], int64(days), 10); if days > 30 { return 0 }; return days`, false},
		{"strconv_itoa", "import \"strconv\"\n", `s := strconv.Itoa(days); if days > 30 { return 0 }; return len(s)`, true},
		{"utf8_rune_len", "import \"unicode/utf8\"\n", `n := utf8.RuneLen(rune(days)); if days > 30 { return 0 }; return n`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := reviewV099WitnessEligible(t, tc.header, tc.body, others); got != tc.wantOK {
				t.Fatalf("eligible = %t, want %t", got, tc.wantOK)
			}
		})
	}
}

// Gemini review: the witness runs as an internal test, so a predeclared name
// redeclared in an internal test file is the one production code calls.
func TestReviewV099SourceWitnessSeesInternalTestFiles(t *testing.T) {
	body := `if days > 30 { return min(days, 1) }; return days`
	if !reviewV099WitnessEligible(t, "", body, nil) {
		t.Fatal("builtin min must be eligible")
	}
	if reviewV099WitnessEligible(t, "", body, map[string]string{"shadow_test.go": "package side\nimport \"os\"\nfunc min(a, b int) int { os.Exit(1); return a }\n"}) {
		t.Fatal("min redeclared in an internal test file must not be eligible")
	}
	if !reviewV099WitnessEligible(t, "", body, map[string]string{
		"ext_test.go": "package side_test\nimport \"os\"\nfunc min(a, b int) int { os.Exit(1); return a }\n",
		"_ignored.go": "package side\nfunc {\n",
	}) {
		t.Fatal("external test packages and files the go tool ignores must not matter")
	}
}

// Gemini review: on a case-insensitive file system a restored symlink and a
// case-folded sibling directory, or a "Testdata" entry of the package, must
// not redirect restored fixtures into the working tree.
func TestReviewV099RestoreNeverWritesThroughLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks are not portable to Windows")
	}
	dir := t.TempDir()
	fixture(t, dir, "pkg/real/keep.txt", "keep\n")
	fixture(t, dir, "pkg/testdata/sub/victim.txt", "from-base\n")
	fixture(t, dir, "pkg/testdata/plain.txt", "plain\n")
	commitPRBase(t, dir)
	// Git trees are case-sensitive: add "Sub" -> "../real" next to "sub/"
	// through the index, which also works when the checkout's file system
	// cannot hold both spellings. "Sub" sorts first, so a one-pass restore
	// would create the link before writing sub/victim.txt.
	hash := exec.Command("git", "hash-object", "-w", "--stdin")
	hash.Dir = dir
	hash.Stdin = strings.NewReader("../real")
	blob, err := hash.Output()
	if err != nil {
		t.Fatal(err)
	}
	runPRGit(t, dir, "update-index", "--add", "--cacheinfo", "120000,"+strings.TrimSpace(string(blob))+",pkg/testdata/Sub")
	// Plumbing keeps the fixture independent of the user's identity and
	// signing configuration.
	plumb := func(stdin string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(stdin)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.org", "GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.org")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	tree := plumb("", "write-tree")
	commit := plumb("add case-folded link\n", "commit-tree", tree, "-p", "HEAD")
	plumb("", "update-ref", "HEAD", commit)
	root, _ := filepath.EvalSymlinks(dir)
	pkg := filepath.Join(root, "pkg")
	dest := t.TempDir()
	if _, err := mirrorPackageDir(pkg, dest); err != nil {
		t.Fatal(err)
	}
	if _, _, err := restorePreviousTestdata(t.Context(), dir, "HEAD", pkg, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(pkg, "real", "victim.txt")); !os.IsNotExist(err) {
		t.Fatalf("restore wrote into the working tree: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dest, "testdata", "plain.txt")); err != nil || string(data) != "plain\n" {
		t.Fatalf("plain fixture: %q, %v", data, err)
	}
}

func TestReviewV099MirrorSkipsTestdataInAnyCase(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	fixture(t, src, "Testdata/keep.txt", "k\n")
	fixture(t, src, "fixture.txt", "f\n")
	if _, err := mirrorPackageDir(src, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "Testdata")); !os.IsNotExist(err) {
		t.Fatalf("Testdata must not be mirrored: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "fixture.txt")); err != nil {
		t.Fatalf("sibling must be mirrored: %v", err)
	}
}

// The restore root refuses a path that passes through a link out of testdata,
// whatever order the entries arrive in.
func TestReviewV099RestoreRootRejectsEscapingParents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks are not portable to Windows")
	}
	outside := t.TempDir()
	dest := t.TempDir()
	testdata := filepath.Join(dest, "testdata")
	if err := os.Mkdir(testdata, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(testdata, "link")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(testdata)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile(filepath.Join("link", "victim.txt"), []byte("x"), 0o600); err == nil {
		t.Fatal("write through an escaping link must fail")
	}
	if _, err := os.Stat(filepath.Join(outside, "victim.txt")); !os.IsNotExist(err) {
		t.Fatalf("file escaped the restore root: %v", err)
	}
}
