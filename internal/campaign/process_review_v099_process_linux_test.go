//go:build linux

package campaign

import (
	"strings"
	"testing"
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
