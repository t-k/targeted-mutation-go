//go:build linux

package campaign

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// linuxNetworkNoneMapBack records whether checkNetworkIsolation verified that
// a nested user namespace can map the outer namespace's root back to the
// invoking uid/gid (unshare --map-user/--map-group, util-linux 2.38+). The
// outer namespace needs root to bring lo up; without the nested namespace the
// test would run as uid 0 and gain CAP_DAC_OVERRIDE over its own files.
var linuxNetworkNoneMapBack struct {
	sync.Mutex
	enabled  bool
	unshare  string
	uid, gid int
}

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
	uid, gid := os.Getuid(), os.Getgid()
	enabled := false
	if uid != 0 {
		probe := exec.CommandContext(ctx, unsharePath, linuxNetworkNoneArgs(unsharePath, uid, gid, true, "id", []string{"-u"})...)
		out, err := probe.Output()
		enabled = err == nil && strings.TrimSpace(string(out)) == strconv.Itoa(uid)
	}
	linuxNetworkNoneMapBack.Lock()
	linuxNetworkNoneMapBack.enabled = enabled
	linuxNetworkNoneMapBack.unshare = unsharePath
	linuxNetworkNoneMapBack.uid, linuxNetworkNoneMapBack.gid = uid, gid
	linuxNetworkNoneMapBack.Unlock()
	return nil
}

// networkNoneIdentityPreserved reports whether --network none runs tests with
// the invoking uid/gid. It is true for a real root user, and otherwise only
// after checkNetworkIsolation verified the nested user namespace works.
func networkNoneIdentityPreserved() bool {
	if os.Getuid() == 0 {
		return true
	}
	linuxNetworkNoneMapBack.Lock()
	defer linuxNetworkNoneMapBack.Unlock()
	return linuxNetworkNoneMapBack.enabled
}

func linuxNetworkNoneArgs(unsharePath string, uid, gid int, mapBack bool, path string, args []string) []string {
	// Bring up loopback inside the isolated network namespace so local fakes (127.0.0.1) still work
	// while all external network traffic fails with ENETUNREACH.
	script := `ip link set lo up && exec "$@"`
	if mapBack {
		// unshare without --fork execs the target, so the test process keeps the
		// PID (and process group) that the caller started.
		script = `ip link set lo up && exec "$0" --user --map-user=` + strconv.Itoa(uid) + ` --map-group=` + strconv.Itoa(gid) + ` -- "$@"`
	}
	wrapped := make([]string, 0, len(args)+8)
	argv0 := "sh"
	if mapBack {
		argv0 = unsharePath
	}
	wrapped = append(wrapped, "--user", "--map-root-user", "--net", "--",
		"sh", "-c", script, argv0, path)
	return append(wrapped, args...)
}

func wrapNetworkNone(path string, args []string) (string, []string) {
	linuxNetworkNoneMapBack.Lock()
	mapBack := linuxNetworkNoneMapBack.enabled
	unsharePath := linuxNetworkNoneMapBack.unshare
	uid, gid := linuxNetworkNoneMapBack.uid, linuxNetworkNoneMapBack.gid
	linuxNetworkNoneMapBack.Unlock()
	return "unshare", linuxNetworkNoneArgs(unsharePath, uid, gid, mapBack, path, args)
}

// networkNoneExtraEnv forces Go's pure resolver inside the network namespace.
// Socket-path UNIX sockets are not scoped by the network namespace, so the
// cgo resolver could still reach systemd-resolved (nss-resolve varlink) and
// leak lookups; the pure resolver only talks to the nameservers in
// /etc/resolv.conf, which are unreachable from the isolated namespace.
func networkNoneExtraEnv(env []string, caseInsensitive bool) []string {
	return appendGODEBUG(env, "netdns=go", caseInsensitive)
}
