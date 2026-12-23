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

// Kills that only colliding tests made and that nobody reran fail the gate, also
// from the checkpoint and without any warning, and no baseline is saved from them.
func TestKillsBeyondTheRerunLimitFailTheGate(t *testing.T) {
	if testing.Short() {
		t.Skip("runs whole campaigns")
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":   "module example.org/shared\n\ngo 1.26.0\n",
		"limit.go": "package shared\n\nfunc A(n int) bool { return n >= 10 }\n\nfunc B(n int) bool { return n >= 20 }\n\nfunc C(n int) bool { return n >= 30 }\n\nfunc D(n int) bool { return n >= 40 }\n",
		// Nothing checks the results, so every kill is false.
		"limit_test.go": `package shared

import (
	"os"
	"testing"
	"time"
)

func TestShared(t *testing.T) {
	for _, n := range []int{9, 10, 11, 19, 20, 21, 29, 30, 31, 39, 40, 41} {
		_, _, _, _ = A(n), B(n), C(n), D(n)
	}
	file, err := os.OpenFile("shared.lock", os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove("shared.lock")
	file.Close()
	time.Sleep(100 * time.Millisecond)
}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	limited := func(ctx context.Context, cfg campaign.Config) (campaign.Report, error) {
		cfg.RerunLimit = 1
		return campaign.Run(ctx, cfg)
	}
	saved := t.TempDir()
	baseline := filepath.Join(saved, "baseline.json")
	common := []string{"analyze", "--dir", dir, "--quiet", "--checkpoint", filepath.Join(saved, "run.jsonl")}
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := executeWithRunner(t.Context(), append(common[:len(common):len(common)], args...), strings.NewReader(""), &out, &errOut, limited)
		return code, out.String(), errOut.String()
	}
	code, out, errOut := run("--jobs", "4", "--checkpoint-exclude", "shared.lock", "--write-baseline", baseline)
	if code != 3 || !strings.Contains(out, "UNSTABLE") || !strings.Contains(errOut, "cannot write a baseline from an incomplete campaign") {
		t.Errorf("exit %d: %s%s", code, out, errOut)
	}
	if _, err := os.Stat(baseline); !os.IsNotExist(err) {
		t.Errorf("a baseline was written: %v", err)
	}
	if code, out, errOut := run("--report-only"); code != 3 || !strings.Contains(out, "UNSTABLE") {
		t.Errorf("--report-only: exit %d: %s%s", code, out, errOut)
	}
}
