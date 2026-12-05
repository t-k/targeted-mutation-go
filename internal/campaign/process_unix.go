//go:build darwin || linux

package campaign

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func newShellCommand(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", command)
}

const defaultKillGrace = 5 * time.Second

var killProcessGroup = func(pid int, sig syscall.Signal) error {
	return syscall.Kill(-pid, sig)
}

func configureProcess(cmd *exec.Cmd) *killGraceOutcome {
	return configureProcessGrace(cmd, defaultKillGrace)
}

func configureProcessGrace(cmd *exec.Cmd, grace time.Duration) *killGraceOutcome {
	outcome := &killGraceOutcome{}
	configureProcessGraceWithOutcome(cmd, grace, outcome)
	return outcome
}

func processGroupAlive(pid int) bool {
	if errors.Is(killProcessGroup(pid, 0), syscall.ESRCH) {
		return false
	}
	if !isLeaderExitedNoReap(pid) {
		return true
	}
	hasOther, known := processGroupHasNonLeader(pid)
	if !known {
		return true
	}
	return hasOther
}

func configureProcessGraceWithOutcome(cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) {
	if outcome == nil {
		outcome = &killGraceOutcome{}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		outcome.mu.Lock()
		defer outcome.mu.Unlock()
		if outcome.cleanupDone {
			return os.ErrProcessDone
		}
		outcome.cancelRan = true
		if cmd.Process == nil || cmd.Process.Pid <= 1 {
			return os.ErrProcessDone
		}
		pid := cmd.Process.Pid
		if grace <= 0 {
			err := killProcessGroup(pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		err := killProcessGroup(pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			if !processGroupAlive(pid) {
				outcome.graceExited = true
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !processGroupAlive(pid) {
			outcome.graceExited = true
			return nil
		}
		err = killProcessGroup(pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			outcome.graceExited = true
			return nil
		}
		outcome.forcedKill = true
		for range 25 {
			if !processGroupAlive(pid) {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		return err
	}
}

func cleanupProcessGroupBeforeReap(pid int, grace time.Duration, outcome *killGraceOutcome) {
	if pid <= 1 {
		return
	}
	hasOther, known := processGroupHasNonLeader(pid)
	if !known {
		// Enumeration unavailable (e.g. restricted /proc or sysctl failure); send a
		// single SIGKILL to the still-pinned PGID so no orphan escapes.
		_ = killProcessGroup(pid, syscall.SIGKILL)
		return
	}
	if !hasOther {
		// Even when enumeration reports no non-leader processes, send a final
		// SIGKILL to the still-pinned PGID (leader is an unreaped zombie so
		// PID/PGID reuse is impossible) to catch any child forked during the scan.
		_ = killProcessGroup(pid, syscall.SIGKILL)
		return
	}
	if grace > 0 {
		_ = killProcessGroup(pid, syscall.SIGTERM)
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			stillHasOther, ok := processGroupHasNonLeader(pid)
			if ok && !stillHasOther {
				if outcome != nil {
					outcome.graceExited = true
				}
				_ = killProcessGroup(pid, syscall.SIGKILL)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	stillHasOther, ok := processGroupHasNonLeader(pid)
	if ok && !stillHasOther {
		if grace > 0 && outcome != nil {
			outcome.graceExited = true
		}
		_ = killProcessGroup(pid, syscall.SIGKILL)
		return
	}
	err := killProcessGroup(pid, syscall.SIGKILL)
	if grace > 0 && outcome != nil {
		if !errors.Is(err, syscall.ESRCH) {
			outcome.forcedKill = true
		} else {
			outcome.graceExited = true
		}
	}
	for range 25 {
		more, ok := processGroupHasNonLeader(pid)
		if !ok || !more {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// runCmdWithCleanup starts cmd, waits for the leader to exit without reaping it
// (WNOWAIT) so its PID/PGID cannot be recycled, cleans up any surviving
// non-leader members of its process group, disables any subsequent cmd.Cancel
// signals under outcome.mu, and finally reaps the leader via cmd.Wait().
func runCmdWithCleanup(ctx, parentCtx context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) error {
	if outcome == nil {
		outcome = &killGraceOutcome{}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	waitErr := waitForLeaderNoReap(pid)
	exitTime := time.Now()
	var ctxErr, parentErr error
	if ctx != nil {
		ctxErr = ctx.Err()
	}
	if parentCtx != nil {
		parentErr = parentCtx.Err()
	}
	outcome.mu.Lock()
	outcome.leaderExitTime = exitTime
	outcome.leaderCtxErr = ctxErr
	outcome.leaderParentErr = parentErr
	if waitErr == nil {
		if outcome.cancelRan {
			cleanupProcessGroupBeforeReap(pid, 0, nil)
		} else {
			cleanupProcessGroupBeforeReap(pid, grace, outcome)
		}
	}
	outcome.cleanupDone = true
	outcome.mu.Unlock()
	return cmd.Wait()
}

func outputWithCleanup(ctx context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := runCmdWithCleanup(ctx, ctx, cmd, grace, outcome)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitErr.Stderr = stderr.Bytes()
	}
	return stdout.Bytes(), err
}

func combinedOutputWithCleanup(ctx context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) ([]byte, error) {
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := runCmdWithCleanup(ctx, ctx, cmd, grace, outcome)
	return out.Bytes(), err
}

func cleanupProcess(cmd *exec.Cmd) {
	cleanupProcessGrace(cmd, 0)
}

func cleanupProcessGrace(cmd *exec.Cmd, grace time.Duration) {
	cleanupProcessGraceWithOutcome(cmd, grace, nil)
}

func cleanupProcessGraceWithOutcome(cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) {
	// Never signal a numeric PGID after the leader has already been reaped
	// (cmd.ProcessState != nil), as the OS may have recycled the PID/PGID.
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 1 || cmd.ProcessState != nil {
		return
	}
	cleanupProcessGroupBeforeReap(cmd.Process.Pid, grace, outcome)
}
