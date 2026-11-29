//go:build darwin || linux

package campaign

import (
	"context"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
)

func TestDogfoodV07KillGraceOutcomeTracking(t *testing.T) {
	// 1. Process traps SIGTERM and exits cleanly within grace -> graceExited=true, forcedKill=false.
	resGrace := runCommandGrace(context.Background(), 200*time.Millisecond, 2*time.Second, t.TempDir(), cleanEnv(),
		"sh", "-c", `trap 'exit 0' TERM; sleep 10`)
	if !resGrace.graceExited || resGrace.forcedKill {
		t.Fatalf("expected graceExited=true, forcedKill=false, got graceExited=%v forcedKill=%v", resGrace.graceExited, resGrace.forcedKill)
	}

	// 2. Process ignores SIGTERM -> grace expires -> SIGKILL -> forcedKill=true.
	resForced := runCommandGrace(context.Background(), 200*time.Millisecond, 100*time.Millisecond, t.TempDir(), cleanEnv(),
		"sh", "-c", `trap '' TERM; sleep 10`)
	if !resForced.forcedKill {
		t.Fatalf("expected forcedKill=true when SIGTERM is ignored, got graceExited=%v forcedKill=%v", resForced.graceExited, resForced.forcedKill)
	}

	// 3. --kill-grace=0s immediate SIGKILL must NOT be counted as grace expired.
	resImmediate := runCommandGrace(context.Background(), 200*time.Millisecond, 0, t.TempDir(), cleanEnv(),
		"sh", "-c", `sleep 10`)
	if resImmediate.forcedKill || resImmediate.graceExited {
		t.Fatalf("expected grace=0s immediate SIGKILL not to count as grace expired/exited, got graceExited=%v forcedKill=%v", resImmediate.graceExited, resImmediate.forcedKill)
	}

	// 4. checkpoint.ReadAll must reject a FIFO without blocking.
	fifo := filepath.Join(t.TempDir(), "pipe.jsonl")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, err := checkpoint.ReadAll[Finding](fifo); err == nil {
		t.Fatal("expected checkpoint.ReadAll to reject FIFO")
	}

	// Ensure sh exists (sanity).
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh unavailable")
	}
}
