//go:build darwin

package campaign

import (
	"context"
	"fmt"
	"os/exec"
)

// darwinLoopbackProfile is the sandbox-exec profile for --network none.
//   - Outbound IP traffic is denied except to the (host-shared) loopback.
//   - mDNSResponder's socket is denied, so names other than those answered
//     from /etc/hosts (e.g. localhost) cannot be resolved; otherwise every
//     lookup would reach the host's DNS servers.
//   - Docker/Podman API sockets are denied so a test cannot ask a container
//     engine to reach the network on its behalf. Other UNIX sockets (local
//     fakes under t.TempDir()) stay usable.
//
// The loopback allow must come last: sandbox rules are evaluated last match
// wins, and placing a later deny for UNIX sockets before it otherwise makes
// the earlier "localhost" allow ineffective.
const darwinLoopbackProfile = `(version 1)(allow default)` +
	`(deny network-outbound (remote ip))` +
	`(deny network-outbound (remote unix-socket (path-literal "/private/var/run/mDNSResponder")))` +
	`(deny network-outbound (remote unix-socket (path-regex #"/(docker|podman)[^/]*\.sock$")))` +
	`(allow network-outbound (remote ip "localhost:*"))`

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

// networkNoneExtraEnv adds nothing on macOS: name resolution goes through
// mDNSResponder, which the sandbox profile denies, while "localhost" is still
// answered from /etc/hosts. Forcing Go's pure resolver would instead send DNS
// over UDP, which could reach a resolver listening on the shared loopback.
func networkNoneExtraEnv(env []string, _ bool) []string { return env }

// networkNoneIdentityPreserved is always true on macOS: sandbox-exec does not
// change the user.
func networkNoneIdentityPreserved() bool { return true }
