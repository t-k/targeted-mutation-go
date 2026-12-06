//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// buildCLI builds this command into a temporary directory.
func buildCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "targeted-mutation-go")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, out)
	}
	return bin
}

// sleepingModule writes a module whose test records its PID and then blocks,
// so a campaign is guaranteed to have a running test process to clean up.
func sleepingModule(t *testing.T) (dir, pidFile string) {
	t.Helper()
	dir = t.TempDir()
	pidFile = filepath.Join(t.TempDir(), "test.pid")
	files := map[string]string{
		"go.mod":    "module example.org/sleepy\n\ngo 1.26.0\n",
		"sleepy.go": "package sleepy\n\nfunc Positive(x int) bool { return x > 0 }\n",
		"sleepy_test.go": `package sleepy

import (
	"os"
	"strconv"
	"testing"
	"time"
)

func TestBlocks(t *testing.T) {
	if !Positive(1) || Positive(0) {
		t.Fatal("wrong")
	}
	if path := os.Getenv("REVIEW_V099_PID_FILE"); path != "" {
		_ = os.WriteFile(path+".tmp", []byte(strconv.Itoa(os.Getpid())), 0o600)
		_ = os.Rename(path+".tmp", path)
	}
	time.Sleep(60 * time.Second)
}
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, pidFile
}

func waitForPIDFile(t *testing.T, path string, limit time.Duration, exited <-chan error) int {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(path); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err == nil && pid > 1 {
				return pid
			}
		}
		select {
		case <-exited:
			t.Fatalf("CLI exited before %s appeared", path)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for %s", path)
	return 0
}

func pidGone(pid int, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func startCLI(t *testing.T, bin, dir, pidFile string, extra ...string) (*exec.Cmd, <-chan error) {
	t.Helper()
	return startCLIWith(t, nil, bin, dir, pidFile, extra...)
}

func startCLIWith(t *testing.T, launcher []string, bin, dir, pidFile string, extra ...string) (*exec.Cmd, <-chan error) {
	t.Helper()
	args := append([]string{"analyze", "--timeout", "120s", "--build-timeout", "120s", "--jobs", "1"}, extra...)
	args = append(args, ".")
	argv := append(append(append([]string{}, launcher...), bin), args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "REVIEW_V099_PID_FILE="+pidFile)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// exited is closed (not sent on) so any number of receivers observe it.
	exited := make(chan error)
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	return cmd, exited
}

// Review v0.9.9 (process, S10): a hangup (closed terminal, dropped SSH) must
// cancel the campaign and tear down the child process groups instead of
// killing the CLI outright and orphaning them.
func TestReviewV099SIGHUPCleansUpChildProcessGroups(t *testing.T) {
	bin := buildCLI(t)
	dir, pidFile := sleepingModule(t)
	cmd, exited := startCLI(t, bin, dir, pidFile)
	testPID := waitForPIDFile(t, pidFile, 90*time.Second, exited)
	t.Cleanup(func() { _ = syscall.Kill(testPID, syscall.SIGKILL) })

	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(30 * time.Second):
		t.Fatal("CLI did not exit within 30s after SIGHUP")
	}
	if !pidGone(testPID, 10*time.Second) {
		t.Fatalf("test process %d survived SIGHUP of the CLI (orphaned process group)", testPID)
	}
}

// Review v0.9.9 (process, S9): after the first interrupt starts a graceful
// shutdown, a second interrupt must terminate the CLI immediately even while
// an after-abnormal-exit hook is running.
func TestReviewV099SecondInterruptForcesExit(t *testing.T) {
	bin := buildCLI(t)
	dir, pidFile := sleepingModule(t)
	hookPIDFile := filepath.Join(t.TempDir(), "hook.pid")
	hook := `echo $$ > ` + hookPIDFile + `.tmp && mv ` + hookPIDFile + `.tmp ` + hookPIDFile + ` && exec sleep 30`
	cmd, exited := startCLI(t, bin, dir, pidFile, "--after-abnormal-exit", hook)
	testPID := waitForPIDFile(t, pidFile, 90*time.Second, exited)
	t.Cleanup(func() { _ = syscall.Kill(testPID, syscall.SIGKILL) })
	t.Cleanup(func() {
		if raw, err := os.ReadFile(hookPIDFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 1 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})

	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	// Either the CLI finishes on its own (the hook is not run for a user
	// cancellation), or the hook starts and a second interrupt must end it.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return
		case <-time.After(20 * time.Millisecond):
		}
		if _, err := os.Stat(hookPIDFile); err == nil {
			break
		}
	}
	if _, err := os.Stat(hookPIDFile); err != nil {
		t.Fatal("CLI neither exited nor started the hook within 15s after the first interrupt")
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("second interrupt did not terminate the CLI within 5s")
	}
	// The forced exit must not leave the hook's process group behind.
	raw, err := os.ReadFile(hookPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	hookPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if !pidGone(hookPID, 5*time.Second) {
		t.Fatalf("hook process %d survived the forced exit", hookPID)
	}
	if !pidGone(testPID, 5*time.Second) {
		t.Fatalf("test process %d survived the forced exit", testPID)
	}
}

// Review v0.9.9 (process, Codex round 1): a campaign started under nohup
// (SIGHUP ignored by the launcher) must keep running on a hangup.
func TestReviewV099NohupKeepsRunningOnSIGHUP(t *testing.T) {
	nohup, err := exec.LookPath("nohup")
	if err != nil {
		t.Skipf("nohup unavailable: %v", err)
	}
	bin := buildCLI(t)
	dir, pidFile := sleepingModule(t)
	cmd, exited := startCLIWith(t, []string{nohup}, bin, dir, pidFile)
	testPID := waitForPIDFile(t, pidFile, 90*time.Second, exited)
	t.Cleanup(func() { _ = syscall.Kill(testPID, syscall.SIGKILL) })

	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
		t.Fatal("CLI started under nohup exited on SIGHUP")
	case <-time.After(3 * time.Second):
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(30 * time.Second):
		t.Fatal("CLI did not exit within 30s after SIGINT")
	}
	if !pidGone(testPID, 10*time.Second) {
		t.Fatalf("test process %d survived interrupt of the CLI", testPID)
	}
}
