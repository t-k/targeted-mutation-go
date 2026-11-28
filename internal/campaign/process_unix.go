//go:build darwin || linux

package campaign

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const defaultKillGrace = 5 * time.Second

var killProcessGroup = func(pid int, sig syscall.Signal) error {
	return syscall.Kill(-pid, sig)
}

func configureProcess(cmd *exec.Cmd) {
	configureProcessGrace(cmd, defaultKillGrace)
}

func configureProcessGrace(cmd *exec.Cmd, grace time.Duration) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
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
			if errors.Is(killProcessGroup(pid, 0), syscall.ESRCH) {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		err = killProcessGroup(pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
}

func cleanupProcess(cmd *exec.Cmd) {
	cleanupProcessGrace(cmd, 0)
}

func cleanupProcessGrace(cmd *exec.Cmd, grace time.Duration) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 1 {
		return
	}
	pid := cmd.Process.Pid
	if errors.Is(killProcessGroup(pid, 0), syscall.ESRCH) {
		return
	}
	if grace > 0 {
		_ = killProcessGroup(pid, syscall.SIGTERM)
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			if errors.Is(killProcessGroup(pid, 0), syscall.ESRCH) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	_ = killProcessGroup(pid, syscall.SIGKILL)
	for range 25 {
		if errors.Is(killProcessGroup(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}
