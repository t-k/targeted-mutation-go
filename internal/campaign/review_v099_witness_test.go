package campaign

import (
	"context"
	"path/filepath"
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
