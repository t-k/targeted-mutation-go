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

func configureProcess(_ *exec.Cmd) {}

func configureProcessGrace(_ *exec.Cmd, _ time.Duration) {}

func configureProcessGraceWithOutcome(_ *exec.Cmd, _ time.Duration, _ *killGraceOutcome) {}

func cleanupProcess(_ *exec.Cmd) {}

func cleanupProcessGrace(_ *exec.Cmd, _ time.Duration) {}

func cleanupProcessGraceWithOutcome(_ *exec.Cmd, _ time.Duration, _ *killGraceOutcome) {}
