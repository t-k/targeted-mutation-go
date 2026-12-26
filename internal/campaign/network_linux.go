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
	enabled, privateTmp bool
	unshare             string
	uid, gid            int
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
		probe := exec.CommandContext(ctx, unsharePath, linuxNetworkNoneArgs(unsharePath, uid, gid, true, false, "id", []string{"-u"})...)
		out, err := probe.Output()
		enabled = err == nil && strings.TrimSpace(string(out)) == strconv.Itoa(uid)
	}
	// Probe the complete optional wrapper, including a bind and uid restoration.
	privateTmp := false
	if info, err := os.Lstat("/tmp"); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		if dir, err := os.MkdirTemp("/tmp", "tmt-probe-"); err == nil {
			defer os.Remove(dir)
			probe := exec.CommandContext(ctx, unsharePath, linuxNamespaceArgs(unsharePath, uid, gid, enabled, true, true, "test", []string{"-d", dir})...)
			privateTmp = probe.Run() == nil
		}
	}
	linuxNetworkNoneMapBack.Lock()
	linuxNetworkNoneMapBack.privateTmp = privateTmp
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

func wrapNetworkNone(path string, args []string) (string, []string) {
	linuxNetworkNoneMapBack.Lock()
	mapBack := linuxNetworkNoneMapBack.enabled
	privateTmp := linuxNetworkNoneMapBack.privateTmp
	unsharePath := linuxNetworkNoneMapBack.unshare
	uid, gid := linuxNetworkNoneMapBack.uid, linuxNetworkNoneMapBack.gid
	linuxNetworkNoneMapBack.Unlock()
	return "unshare", linuxNetworkNoneArgs(unsharePath, uid, gid, mapBack, privateTmp, path, args)
}

// networkNoneExtraEnv forces Go's pure resolver inside the network namespace.
// Socket-path UNIX sockets are not scoped by the network namespace, so the
// cgo resolver could still reach systemd-resolved (nss-resolve varlink) and
// leak lookups; the pure resolver only talks to the nameservers in
// /etc/resolv.conf, which are unreachable from the isolated namespace.
func networkNoneExtraEnv(env []string, caseInsensitive bool) []string {
	return appendGODEBUG(env, "netdns=go", caseInsensitive)
}
