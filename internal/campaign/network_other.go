//go:build !darwin && !linux

package campaign

import (
	"context"
	"fmt"
)

func checkNetworkIsolation(_ context.Context) error {
	return fmt.Errorf("--network none is only supported on Linux and macOS")
}

func wrapNetworkNone(path string, args []string) (string, []string) {
	return path, args
}

func networkNoneExtraEnv(env []string, _ bool) []string { return env }

func networkNoneIdentityPreserved() bool { return true }
