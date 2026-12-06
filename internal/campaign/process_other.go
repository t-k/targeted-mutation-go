//go:build !darwin && !linux && !windows

package campaign

import (
	"context"
	"os/exec"
	"time"
)

func newShellCommand(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", command)
}

const defaultKillGrace = 5 * time.Second

func configureProcess(_ *exec.Cmd) *killGraceOutcome { return &killGraceOutcome{} }

func configureProcessGrace(_ *exec.Cmd, _ time.Duration) *killGraceOutcome {
	return &killGraceOutcome{}
}

func configureProcessGraceWithOutcome(_ *exec.Cmd, _ time.Duration, _ *killGraceOutcome) {}

func runCmdWithCleanup(_ context.Context, _ context.Context, cmd *exec.Cmd, _ time.Duration, _ *killGraceOutcome) error {
	return cmd.Run()
}

func outputWithCleanup(_ context.Context, cmd *exec.Cmd, _ time.Duration, _ *killGraceOutcome) ([]byte, error) {
	return cmd.Output()
}

func combinedOutputWithCleanup(_ context.Context, cmd *exec.Cmd, _ time.Duration, _ *killGraceOutcome) ([]byte, error) {
	return cmd.CombinedOutput()
}

func cleanupProcess(_ *exec.Cmd) {}

func cleanupProcessGrace(_ *exec.Cmd, _ time.Duration) {}

func cleanupProcessGraceWithOutcome(_ *exec.Cmd, _ time.Duration, _ *killGraceOutcome) {}

func checkProcessEnumeration() error { return nil }
