//go:build windows

package campaign

import (
	"os"
	"os/exec"
	"time"
)

const defaultKillGrace = 5 * time.Second

func configureProcess(cmd *exec.Cmd) {
	configureProcessGrace(cmd, defaultKillGrace)
}

func configureProcessGrace(cmd *exec.Cmd, _ time.Duration) {
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return cmd.Process.Kill()
	}
}

func cleanupProcess(cmd *exec.Cmd) {
	cleanupProcessGrace(cmd, 0)
}

func cleanupProcessGrace(cmd *exec.Cmd, _ time.Duration) {
	if cmd == nil || cmd.Process == nil || cmd.ProcessState != nil {
		return
	}
	_ = cmd.Process.Kill()
}
