//go:build linux

package campaign

import (
	"context"
	"fmt"
	"os/exec"
)

func checkNetworkIsolation(ctx context.Context) error {
	unsharePath, err := exec.LookPath("unshare")
	if err != nil {
		return fmt.Errorf("--network none requires unshare on Linux: %w", err)
	}
	if _, err := exec.LookPath("ip"); err != nil {
		return fmt.Errorf("--network none requires ip (iproute2) on Linux to bring up loopback (lo) inside the isolated network namespace: %w", err)
	}
	cmd := exec.CommandContext(ctx, unsharePath, "--user", "--map-root-user", "--net", "--", "sh", "-c", "ip link set lo up")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("--network none probe failed via unshare + ip link set lo up (user/net namespaces may be disabled or iproute2 unavailable; on Ubuntu 24.04+, check sysctl kernel.apparmor_restrict_unprivileged_userns or configure an AppArmor profile permitting userns for unshare): %v (%s)", err, string(out))
	}
	return nil
}

func wrapNetworkNone(path string, args []string) (string, []string) {
	// Bring up loopback inside the isolated network namespace so local fakes (127.0.0.1) still work
	// while all external network traffic fails with ENETUNREACH.
	wrapped := make([]string, 0, len(args)+8)
	wrapped = append(wrapped, "--user", "--map-root-user", "--net", "--",
		"sh", "-c", `ip link set lo up && exec "$@"`, "sh", path)
	wrapped = append(wrapped, args...)
	return "unshare", wrapped
}

// networkNoneExtraEnv forces Go's pure resolver inside the network namespace.
// Socket-path UNIX sockets are not scoped by the network namespace, so the
// cgo resolver could still reach systemd-resolved (nss-resolve varlink) and
// leak lookups; the pure resolver only talks to the nameservers in
// /etc/resolv.conf, which are unreachable from the isolated namespace.
func networkNoneExtraEnv(env []string, caseInsensitive bool) []string {
	return appendGODEBUG(env, "netdns=go", caseInsensitive)
}
