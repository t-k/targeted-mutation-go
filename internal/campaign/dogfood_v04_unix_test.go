//go:build darwin || linux

package campaign

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunCommandGraceSendsSIGTERMOnTimeout(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "cleaned.up")
	// Script traps SIGTERM, writes marker file, and exits cleanly.
	script := `trap 'printf ok > "$1"; exit 0' TERM; while true; do sleep 0.05; done`
	res := runCommandGrace(
		context.Background(),
		250*time.Millisecond,
		2*time.Second,
		dir,
		cleanEnv(),
		"sh",
		"-c",
		script,
		"sh",
		marker,
	)
	if res.kind != "timeout" {
		t.Fatalf("expected timeout result, got %+v", res)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "ok" {
		t.Fatalf("expected SIGTERM trap cleanup to run during kill-grace, got data=%q err=%v", string(data), err)
	}
}
