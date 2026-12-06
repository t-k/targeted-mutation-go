//go:build darwin || linux

package campaign

import (
	"context"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestCrossCheckUnixCleanupNeverSignalsAfterReap(t *testing.T) {
	dir := t.TempDir()

	// 1. Command with NO orphan child must not call killProcessGroup at all.
	var signals []syscall.Signal
	origKill := killProcessGroup
	killProcessGroup = func(pid int, sig syscall.Signal) error {
		signals = append(signals, sig)
		return origKill(pid, sig)
	}
	t.Cleanup(func() { killProcessGroup = origKill })

	// 1. Clean command must only signal before reap (ProcessState == nil), and never after reap.
	cmdClean := exec.CommandContext(context.Background(), "sh", "-c", "exit 0")
	cmdClean.Dir = dir
	outcomeClean := configureProcessGrace(cmdClean, 2*time.Second)
	cleanSignaledAfterReap := false
	killProcessGroup = func(pid int, sig syscall.Signal) error {
		if cmdClean.ProcessState != nil {
			cleanSignaledAfterReap = true
		}
		signals = append(signals, sig)
		return origKill(pid, sig)
	}
	if err := runCmdWithCleanup(context.Background(), context.Background(), cmdClean, 2*time.Second, outcomeClean); err != nil {
		t.Fatalf("clean command failed: %v", err)
	}
	if cleanSignaledAfterReap {
		t.Fatal("killProcessGroup was called after cmdClean was reaped")
	}
	beforePostReap := len(signals)
	// Calling cleanupProcess or cmd.Cancel after cmd.Wait() must be a no-op.
	cleanupProcess(cmdClean)
	_ = cmdClean.Cancel()
	if len(signals) != beforePostReap {
		t.Fatalf("cleanup/cancel after reap must not signal recycled PGID, got %v", signals[beforePostReap:])
	}

	// 2. Command WITH orphan child must signal ONLY while cmd.ProcessState == nil (before reap).
	cmdOrphan := exec.CommandContext(context.Background(), "sh", "-c", `sleep 30 </dev/null >/dev/null 2>&1 &`)
	cmdOrphan.Dir = dir
	outcomeOrphan := configureProcessGrace(cmdOrphan, 50*time.Millisecond)
	signaledAfterReap := false
	signaledCount := 0
	killProcessGroup = func(pid int, sig syscall.Signal) error {
		signaledCount++
		if cmdOrphan.ProcessState != nil {
			signaledAfterReap = true
		}
		return origKill(pid, sig)
	}
	if err := runCmdWithCleanup(context.Background(), context.Background(), cmdOrphan, 50*time.Millisecond, outcomeOrphan); err != nil {
		t.Fatalf("orphan command failed: %v", err)
	}
	if signaledAfterReap {
		t.Fatal("killProcessGroup was called after cmd.Wait() reaped the leader")
	}
	if signaledCount == 0 {
		t.Fatal("expected killProcessGroup to clean up surviving orphan child before reap")
	}

	// 3. Leader exiting cleanly within limit must NOT be misclassified as timeout
	// even if cleaning up a SIGTERM-ignoring orphan child exceeds the trial limit.
	killProcessGroup = origKill
	readyFile := filepath.Join(dir, "trap-ready")
	res := runCommandGrace(
		context.Background(),
		200*time.Millisecond,
		350*time.Millisecond,
		dir,
		cleanEnv(),
		"sh",
		"-c",
		`(trap '' TERM; : > "$1"; sleep 30) </dev/null >/dev/null 2>&1 & while [ ! -f "$1" ]; do sleep 0.01; done`,
		"sh",
		readyFile,
	)
	if res.kind != "passed" {
		t.Fatalf("expected clean leader with SIGTERM-ignoring orphan to remain passed (not timeout), got %+v", res)
	}
	if !res.forcedKill {
		t.Fatalf("expected forcedKill=true for SIGTERM-ignoring orphan, got %+v", res)
	}
}

func TestCrossCheckExternalSignalKillIsIncompleteNotKilled(t *testing.T) {
	skipSlowInShort(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "baseline-done")
	fixture(t, dir, "go.mod", "module example.org/sigkill\n\ngo 1.26.0\n")
	fixture(t, dir, "calc.go", `package sigkill

func Positive(x int) bool {
	return x > 0
}
`)
	// Baseline passes and writes marker; subsequent mutant trial simulates the OS
	// killing the test binary with SIGKILL after the test starts.
	fixture(t, dir, "calc_test.go", `package sigkill

import (
	"os"
	"syscall"
	"testing"
)

func TestPositive(t *testing.T) {
	marker := `+`"`+filepath.ToSlash(marker)+`"`+`
	if _, err := os.Stat(marker); err == nil {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
	if !Positive(1) || Positive(0) {
		t.Fatal("unexpected")
	}
	if err := os.WriteFile(marker, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
}
`)

	rep, err := Run(context.Background(), Config{
		Dir:            dir,
		Patterns:       []string{"."},
		SourceOnly:     true,
		Jobs:           1,
		Timeout:        15 * time.Second,
		KilledFindings: true,
	})
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if rep.Killed != 0 {
		t.Fatalf("external SIGKILL must not be counted as mutant kill, got Killed=%d Findings=%+v", rep.Killed, rep.Findings)
	}
	if rep.Incomplete == 0 {
		t.Fatalf("external SIGKILL must mark trial incomplete, got %+v", rep)
	}
}
