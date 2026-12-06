package campaign

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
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
