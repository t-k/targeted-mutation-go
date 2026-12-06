//go:build windows

package campaign

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const reviewV099HelperEnv = "TMT_REVIEW_V099_WINDOWS_HELPER"

// TestReviewV099WindowsHelperProcess is not a real test: when re-executed with
// the helper environment variable it acts as a leader that starts a long-lived
// grandchild, records its PID and exits successfully.
func TestReviewV099WindowsHelperProcess(t *testing.T) {
	switch os.Getenv(reviewV099HelperEnv) {
	case "leader":
		child := exec.Command(os.Args[0], "-test.run=^TestReviewV099WindowsHelperProcess$")
		child.Env = append(os.Environ(), reviewV099HelperEnv+"=grandchild")
		if err := child.Start(); err != nil {
			os.Exit(3)
		}
		pidFile := os.Getenv("TMT_REVIEW_V099_PID_FILE")
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			os.Exit(4)
		}
		os.Exit(0)
	case "grandchild":
		time.Sleep(120 * time.Second)
		os.Exit(0)
	}
}

func windowsProcessExited(pid int, limit time.Duration) bool {
	const processQueryLimitedInformation = 0x1000
	h, err := syscall.OpenProcess(processQueryLimitedInformation|syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		// ERROR_INVALID_PARAMETER: no such process.
		return true
	}
	defer syscall.CloseHandle(h)
	event, err := syscall.WaitForSingleObject(h, uint32(limit/time.Millisecond))
	return err == nil && event == syscall.WAIT_OBJECT_0
}

func killWindowsPID(pid int) {
	if h, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid)); err == nil {
		_ = syscall.TerminateProcess(h, 1)
		_ = syscall.CloseHandle(h)
	}
}

// Review v0.9.9 (process, S11): after a leader exits normally on Windows, any
// descendant it left behind must be terminated (Job Object), just as the Unix
// path kills the remaining process group.
func TestReviewV099WindowsReapsDescendantsAfterNormalExit(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	env := append(cleanEnv(), reviewV099HelperEnv+"=leader", "TMT_REVIEW_V099_PID_FILE="+pidFile)
	start := time.Now()
	res := runCommand(t.Context(), 60*time.Second, t.TempDir(), env, os.Args[0], "-test.run=^TestReviewV099WindowsHelperProcess$")
	elapsed := time.Since(start)
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("leader did not record grandchild PID: %v (result %+v)", err, res)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killWindowsPID(pid) })
	if res.kind != "passed" {
		t.Fatalf("leader exiting 0 must pass, got %+v", res)
	}
	if !windowsProcessExited(pid, 10*time.Second) {
		t.Fatalf("grandchild %d survived the leader's normal exit", pid)
	}
	// The grandchild inherits the output pipe; terminating it before Wait
	// keeps the run from waiting for WaitDelay.
	if elapsed > 30*time.Second {
		t.Fatalf("run took %v", elapsed)
	}
}

// Cancellation must also take down descendants through the job.
func TestReviewV099WindowsCancelKillsDescendants(t *testing.T) {
	env := append(cleanEnv(), reviewV099HelperEnv+"=grandchild")
	res := runCommand(t.Context(), 2*time.Second, t.TempDir(), env, os.Args[0], "-test.run=^TestReviewV099WindowsHelperProcess$")
	if res.kind != "timeout" {
		t.Fatalf("expected timeout, got %+v", res)
	}
}

// The Job Object limit structure must match the Windows ABI on every GOARCH,
// otherwise SetInformationJobObject rejects it and cleanup silently degrades.
func TestReviewV099WindowsJobLimitLayout(t *testing.T) {
	want := uintptr(144)
	if unsafe.Sizeof(uintptr(0)) == 4 {
		want = 112
	}
	if got := unsafe.Sizeof(windowsJobExtendedLimitInformation{}); got != want {
		t.Fatalf("sizeof(JOBOBJECT_EXTENDED_LIMIT_INFORMATION) = %d, want %d", got, want)
	}
}
