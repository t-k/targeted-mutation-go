//go:build linux

package campaign

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Review v0.9.9 (process): inside the network namespace Go programs must use
// the pure resolver so nss-resolve's UNIX socket cannot carry lookups out.
func TestReviewV099LinuxNetworkNoneForcesPureGoResolver(t *testing.T) {
	env := isolatedCommandEnv([]string{"GODEBUG=x=1"}, true, false)
	if !slicesContains(env, "GODEBUG=x=1,netdns=go") {
		t.Fatalf("expected netdns=go appended, got %v", env)
	}
}

func slicesContains(values []string, want string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) == want {
			return true
		}
	}
	return false
}

// Review v0.9.9 (process): inside --network none the test must see the
// invoking user's uid/gid, not uid 0 of the outer user namespace, whenever
// util-linux supports mapping back (unshare --map-user, 2.38+).
func TestReviewV099LinuxNetworkNoneKeepsInvokingUID(t *testing.T) {
	requireNetworkIsolation(t)
	if !networkNoneIdentityPreserved() {
		if os.Getenv("TMT_REQUIRE_NETWORK_ISOLATION") == "1" {
			t.Fatal("TMT_REQUIRE_NETWORK_ISOLATION=1 but unshare cannot map back to the invoking uid/gid (needs util-linux 2.38+)")
		}
		t.Skip("unshare --map-user unavailable; --network none runs as uid 0 of the user namespace")
	}
	res := runCommandIsolated(t.Context(), 20*time.Second, time.Second, true, t.TempDir(), cleanEnv(), "sh", "-c", "id -u; id -g; ip -o link show | wc -l")
	if res.kind != "passed" {
		t.Fatalf("id under --network none failed: %+v", res)
	}
	fields := strings.Fields(res.detail)
	want := []string{strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid()), "1"}
	if strings.Join(fields, " ") != strings.Join(want, " ") {
		t.Fatalf("expected uid gid and only lo (%v), got %q", want, res.detail)
	}
}
