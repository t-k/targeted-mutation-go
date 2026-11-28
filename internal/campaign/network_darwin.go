//go:build darwin

package campaign

import (
	"context"
	"fmt"
	"os/exec"
)

const darwinLoopbackProfile = `(version 1)(allow default)(deny network-outbound (remote ip))(allow network-outbound (remote ip "localhost:*"))`

func checkNetworkIsolation(ctx context.Context) error {
	sandboxPath, err := exec.LookPath("sandbox-exec")
	if err != nil {
		return fmt.Errorf("--network none requires sandbox-exec on macOS: %w", err)
	}
	cmd := exec.CommandContext(ctx, sandboxPath, "-p", darwinLoopbackProfile, "/usr/bin/true")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("--network none probe failed via sandbox-exec: %v (%s)", err, string(out))
	}
	return nil
}

func wrapNetworkNone(path string, args []string) (string, []string) {
	wrapped := make([]string, 0, len(args)+3)
	wrapped = append(wrapped, "-p", darwinLoopbackProfile, path)
	wrapped = append(wrapped, args...)
	return "sandbox-exec", wrapped
}
