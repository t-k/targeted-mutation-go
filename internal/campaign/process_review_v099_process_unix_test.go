//go:build darwin || linux

package campaign

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Review v0.9.9 (process): a leader that is merely stopped (SIGSTOP, SIGTTIN)
// must not be treated as exited. On macOS waitid(WEXITED|WNOWAIT) also returns
// for stopped children, so the si_code has to be checked.
func TestReviewV099StoppedLeaderIsNotExited(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// Give the kernel time to deliver the stop and post the state change.
	time.Sleep(200 * time.Millisecond)
	if isLeaderExitedNoReap(pid) {
		t.Fatal("stopped leader must not be reported as exited")
	}

	waited := make(chan error, 1)
	go func() { waited <- waitForLeaderNoReap(pid) }()
	select {
	case err := <-waited:
		t.Fatalf("waitForLeaderNoReap returned for a stopped leader: %v", err)
	case <-time.After(500 * time.Millisecond):
	}

	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if isLeaderExitedNoReap(pid) {
		t.Fatal("continued leader must not be reported as exited")
	}

	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("waitForLeaderNoReap after SIGKILL: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waitForLeaderNoReap did not return after the leader was killed")
	}
	if !isLeaderExitedNoReap(pid) {
		t.Fatal("killed leader must be reported as exited before reaping")
	}
}

// Review v0.9.9 (process): when process-group membership cannot be enumerated
// (Linux /proc mounted with hidepid, sysctl failure), the cancel path must not
// burn the whole kill grace waiting for an answer it can never get. It sends
// SIGKILL at once and reports the case separately from grace expiry.
func TestReviewV099UnknownEnumerationSkipsGraceWait(t *testing.T) {
	orig := processGroupMembers
	processGroupMembers = func(int) (bool, bool) { return false, false }
	t.Cleanup(func() { processGroupMembers = orig })

	start := time.Now()
	res := runCommandGrace(t.Context(), 300*time.Millisecond, 5*time.Second, t.TempDir(), cleanEnv(), "sleep", "30")
	elapsed := time.Since(start)
	if res.kind != "timeout" {
		t.Fatalf("expected timeout, got %+v", res)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("unknown enumeration must not wait for the 5s grace, took %v", elapsed)
	}
	if res.forcedKill || res.graceExited {
		t.Fatalf("unknown enumeration must not count as grace expiry/exit, got forcedKill=%v graceExited=%v", res.forcedKill, res.graceExited)
	}
	if !res.graceUnknown {
		t.Fatal("expected graceUnknown to be reported for the separate statistic")
	}
}

func TestReviewV099ProcessEnumerationAvailableOnUnrestrictedHost(t *testing.T) {
	if err := checkProcessEnumeration(); err != nil {
		t.Skipf("process enumeration restricted on this host: %v", err)
	}
	if _, known := processGroupHasNonLeader(syscall.Getpid()); !known {
		t.Fatal("checkProcessEnumeration returned nil but enumeration is unknown")
	}
}

// requireNetworkIsolation skips when --network none cannot be set up here,
// unless TMT_REQUIRE_NETWORK_ISOLATION=1 (CI) makes that a hard failure.
func requireNetworkIsolation(t *testing.T) {
	t.Helper()
	if err := checkNetworkIsolation(t.Context()); err != nil {
		if os.Getenv("TMT_REQUIRE_NETWORK_ISOLATION") == "1" {
			t.Fatalf("TMT_REQUIRE_NETWORK_ISOLATION=1 but network isolation is unavailable: %v", err)
		}
		t.Skipf("network isolation unavailable in this environment: %v", err)
	}
}

// Review v0.9.9 (process, S12): the child started under --network none must not
// receive proxy or container-daemon variables even when the caller passes them.
func TestReviewV099NetworkNoneChildDoesNotReceiveProxyEnv(t *testing.T) {
	requireNetworkIsolation(t)
	env := append(cleanEnv(),
		"HTTPS_PROXY=http://127.0.0.1:7890", "http_proxy=http://127.0.0.1:7890",
		"ALL_PROXY=socks5://127.0.0.1:7891", "NO_PROXY=internal", "DOCKER_HOST=unix:///tmp/docker.sock",
		"TMT_REVIEW_MARKER=kept")
	res := runCommandIsolated(t.Context(), 20*time.Second, time.Second, true, t.TempDir(), env, "sh", "-c", "env")
	if res.kind != "passed" {
		t.Fatalf("env under --network none failed: %+v", res)
	}
	for _, leaked := range []string{"HTTPS_PROXY=", "http_proxy=", "ALL_PROXY=", "NO_PROXY=", "DOCKER_HOST="} {
		for _, line := range strings.Split(res.detail, "\n") {
			if strings.HasPrefix(line, leaked) {
				t.Errorf("child received %q under --network none", line)
			}
		}
	}
	if !strings.Contains(res.detail, "TMT_REVIEW_MARKER=kept") {
		t.Fatalf("unrelated variables must be kept, env output:\n%s", res.detail)
	}
}
