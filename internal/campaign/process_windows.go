//go:build windows

package campaign

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func newShellCommand(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: `cmd.exe /d /s /c "` + command + `"`,
	}
	return cmd
}

const defaultKillGrace = 5 * time.Second

func configureProcess(cmd *exec.Cmd) {
	configureProcessGrace(cmd, defaultKillGrace)
}

func configureProcessGrace(cmd *exec.Cmd, grace time.Duration) {
	configureProcessGraceWithOutcome(cmd, grace, nil)
}

func configureProcessGraceWithOutcome(cmd *exec.Cmd, _ time.Duration, outcome *killGraceOutcome) {
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if outcome != nil {
			outcome.cancelRan = true
		}
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return cmd.Process.Kill()
	}
}

func cleanupProcess(cmd *exec.Cmd) {
	cleanupProcessGrace(cmd, 0)
}

func cleanupProcessGrace(cmd *exec.Cmd, grace time.Duration) {
	cleanupProcessGraceWithOutcome(cmd, grace, nil)
}

func cleanupProcessGraceWithOutcome(cmd *exec.Cmd, _ time.Duration, _ *killGraceOutcome) {
	if cmd == nil || cmd.Process == nil || cmd.ProcessState != nil {
		return
	}
	_ = cmd.Process.Kill()
}
