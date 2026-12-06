package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --report-only SARIF must resolve paths against the directory recorded in the
// checkpoint, not the CLI's --dir (which defaults to the cwd).
func TestReviewV099ReportOnlySARIFUsesCheckpointDir(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":      "module example.org/rosarif\n\ngo 1.26.0\n",
		"lib.go":      "package rosarif\nfunc Ok(x int) bool { return x >= 1 }\n",
		"lib_test.go": "package rosarif\nimport \"testing\"\nfunc TestOk(t *testing.T) { if !Ok(2) { t.Fatal(\"fail\") } }\n",
	}
	for path, data := range files {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ckpt := filepath.Join(dir, "ckpt.jsonl")
	var stdout, stderr bytes.Buffer
	if code := Execute(context.Background(), []string{"analyze", "--dir", dir, "--checkpoint", ckpt, "--jobs=1", "."}, &stdout, &stderr); code != 2 {
		t.Fatalf("expected exit 2 (gap), got %d: %s", code, &stderr)
	}
	other := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	code := Execute(context.Background(), []string{"analyze", "--dir", other, "--checkpoint", ckpt, "--report-only", "--format", "sarif"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("expected exit 2 from completed checkpoint, got %d: %s", code, &stderr)
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	if !strings.Contains(stdout.String(), filepath.ToSlash(realDir)) {
		t.Fatalf("SARIF base does not point at the checkpoint dir %s:\n%s", realDir, stdout.String())
	}
}
