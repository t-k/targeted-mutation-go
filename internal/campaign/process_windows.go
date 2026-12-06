//go:build windows

package campaign

import (
	"context"
	"os"
	"os/exec"
	"strconv"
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

func killWindowsProcessTree(proc *os.Process) error {
	if proc == nil {
		return os.ErrProcessDone
	}
	if proc.Pid > 0 {
		if exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(proc.Pid)).Run() == nil {
			return nil
		}
	}
	return proc.Kill()
}

func configureProcess(cmd *exec.Cmd) *killGraceOutcome {
	return configureProcessGrace(cmd, defaultKillGrace)
}

func configureProcessGrace(cmd *exec.Cmd, grace time.Duration) *killGraceOutcome {
	outcome := &killGraceOutcome{}
	configureProcessGraceWithOutcome(cmd, grace, outcome)
	return outcome
}

func configureProcessGraceWithOutcome(cmd *exec.Cmd, _ time.Duration, outcome *killGraceOutcome) {
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if outcome != nil {
			outcome.cancelRan = true
		}
		return killWindowsProcessTree(cmd.Process)
	}
}

func runCmdWithCleanup(_ context.Context, _ context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) error {
	err := cmd.Run()
	cleanupProcessGraceWithOutcome(cmd, grace, outcome)
	return err
}

func outputWithCleanup(_ context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) ([]byte, error) {
	out, err := cmd.Output()
	cleanupProcessGraceWithOutcome(cmd, grace, outcome)
	return out, err
}

func combinedOutputWithCleanup(_ context.Context, cmd *exec.Cmd, grace time.Duration, outcome *killGraceOutcome) ([]byte, error) {
	out, err := cmd.CombinedOutput()
	cleanupProcessGraceWithOutcome(cmd, grace, outcome)
	return out, err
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
	_ = killWindowsProcessTree(cmd.Process)
}

// checkProcessEnumeration is a no-op on Windows: descendants are tracked with
// a Job Object instead of process-group enumeration.
func checkProcessEnumeration() error { return nil }
