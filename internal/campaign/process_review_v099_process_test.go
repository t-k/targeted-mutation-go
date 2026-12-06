package campaign

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Review v0.9.9 (process): a test's own t.Log output that happens to end with
// "signal: killed" must not be treated as external signal termination, while
// the go command's "signal: killed" concatenated to unterminated test output
// (fixed by cross_check_v098_test.go) must still be detected.
func TestReviewV099ExternalSignalSuffixIgnoresTestLogLines(t *testing.T) {
	cases := []struct {
		name string
		line string
		want bool
	}{
		{"exact", "signal: killed", true},
		{"exact with newline", "signal: killed\n", true},
		{"concatenated unterminated output", "progresssignal: killed\n", true},
		{"concatenated with colon", "progress: signal: terminated", true},
		{"t.Log line", "    client_test.go:12: exec: child: signal: killed\n", false},
		{"t.Error line", "    pkg_test.go:120: wait: exit status: signal: terminated\n", false},
		{"indented partial output", "    finishing cleanup...signal: killed\n", true},
		{"tab indented partial output", "\tprogresssignal: interrupt\n", true},
		{"SIGQUIT dump", "SIGQUIT: quit", true},
		{"unrelated", "ok example.org/p", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := isExternalSignalLine(tc.line); got != tc.want {
				t.Fatalf("isExternalSignalLine(%q) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

func TestReviewV099TestLogSignalSuffixClassifiesAsFailedNotSignal(t *testing.T) {
	var out commandOutput
	_, _ = out.Write([]byte(
		`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
			`{"Action":"output","Package":"example.org/p","Test":"TestA","Output":"    a_test.go:9: exec: child: signal: killed\n"}` + "\n" +
			`{"Action":"fail","Package":"example.org/p","Test":"TestA"}` + "\n" +
			`{"Action":"fail","Package":"example.org/p"}` + "\n",
	))
	out.finish()
	res := commandResult{
		failed:       out.failed,
		packages:     out.packages,
		startedPkgs:  out.startedPkgs,
		inflight:     out.inflightTests(),
		exitCode:     1,
		signalKilled: out.signalKilled && !out.crashed,
	}
	classifyCommandResult(&res, &exec.ExitError{}, &out, false, false, nil, 1)
	if res.signalKilled || res.abnormalExit || res.kind != "failed" {
		t.Fatalf("t.Log ending with signal: killed must be a plain failure, got kind=%s signalKilled=%v abnormal=%v(%s)", res.kind, res.signalKilled, res.abnormalExit, res.abnormalReason)
	}
}

// Review v0.9.9 (process, S12/S13): under --network none the test process must
// not inherit proxy variables (a loopback proxy would relay traffic outside on
// macOS) nor container/bus daemon endpoints. Driven by the PICT table
// verification/pict/review-v099-process-network-env.tsv.
func TestReviewV099NetworkNoneEnvScrubPICT(t *testing.T) {
	data, err := os.ReadFile("../../verification/pict/review-v099-process-network-env.tsv")
	if err != nil {
		t.Fatal(err)
	}
	scrubbed := map[string]bool{
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true, "FTP_PROXY": true,
		"DOCKER_HOST": true, "CONTAINER_HOST": true, "DBUS_SESSION_BUS_ADDRESS": true,
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		t.Fatal("empty PICT table")
	}
	for i, line := range lines[1:] {
		cols := strings.Split(line, "\t")
		if len(cols) != 4 {
			t.Fatalf("row %d: malformed %q", i, line)
		}
		variable, letterCase, network, envCase := cols[0], cols[1], cols[2], cols[3]
		key := variable
		switch letterCase {
		case "lower":
			key = strings.ToLower(variable)
		case "mixed":
			key = strings.ToUpper(variable[:1]) + strings.ToLower(variable[1:])
		}
		entry := key + "=value-" + strings.ToLower(variable)
		base := []string{"KEEP_ME=1", entry}
		env := isolatedCommandEnv(base, network == "none", envCase == "insensitive")
		has := false
		for _, e := range env {
			if e == entry {
				has = true
			}
		}
		wantRemoved := network == "none" && scrubbed[variable]
		if has == wantRemoved {
			t.Errorf("row %d %v: entry %q present=%v, want removed=%v (env=%v)", i, cols, entry, has, wantRemoved, env)
		}
		if !strings.Contains(strings.Join(env, "\n"), "KEEP_ME=1") {
			t.Errorf("row %d: unrelated variable dropped: %v", i, env)
		}
	}
}

func TestReviewV099AppendGODEBUG(t *testing.T) {
	got := appendGODEBUG([]string{"A=1", "GODEBUG=x=1"}, "netdns=go", false)
	if strings.Join(got, " ") != "A=1 GODEBUG=x=1,netdns=go" {
		t.Fatalf("append to existing GODEBUG: %v", got)
	}
	got = appendGODEBUG([]string{"A=1"}, "netdns=go", false)
	if strings.Join(got, " ") != "A=1 GODEBUG=netdns=go" {
		t.Fatalf("create GODEBUG: %v", got)
	}
	got = appendGODEBUG([]string{"godebug=x=1"}, "netdns=go", true)
	if strings.Join(got, " ") != "GODEBUG=x=1,netdns=go" {
		t.Fatalf("case-insensitive GODEBUG: %v", got)
	}
}

// Review v0.9.9 (process, Codex round 1): helper output capture keeps only a
// bounded prefix and suffix of stderr, like exec.Cmd.Output does.
func TestReviewV099BoundedStderrKeepsPrefixAndSuffix(t *testing.T) {
	w := &boundedStderr{limit: 4}
	_, _ = w.Write([]byte("abcdef"))
	_, _ = w.Write([]byte("ghijkl"))
	got := string(w.Bytes())
	if !strings.HasPrefix(got, "abcd") || !strings.HasSuffix(got, "ijkl") || !strings.Contains(got, "omitting 4 bytes") {
		t.Fatalf("unexpected bounded stderr %q", got)
	}
	small := &boundedStderr{limit: 4}
	_, _ = small.Write([]byte("abcdefgh"))
	if string(small.Bytes()) != "abcdefgh" {
		t.Fatalf("output within 2*limit must be kept intact, got %q", small.Bytes())
	}
}

// Review v0.9.9 (process, Codex round 2): a forced shutdown must not miss a
// process group that is being started concurrently, and no new process may
// start once the forced shutdown has begun.
func TestReviewV099ForcedShutdownSerializesWithStart(t *testing.T) {
	var reg processRegistry
	var outcome killGraceOutcome
	inside := make(chan struct{})
	release := make(chan struct{})
	killed := make(chan struct{}, 1)
	startDone := make(chan error, 1)
	go func() {
		startDone <- reg.start(&outcome, func() (func(), error) {
			close(inside)
			<-release
			return func() { killed <- struct{}{} }, nil
		})
	}()
	<-inside
	sweepDone := make(chan struct{})
	go func() {
		reg.killAll()
		close(sweepDone)
	}()
	select {
	case <-sweepDone:
		t.Fatal("forced shutdown finished while a start was still registering its process group")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-startDone; err != nil {
		t.Fatalf("start: %v", err)
	}
	<-sweepDone
	select {
	case <-killed:
	default:
		t.Fatal("process group registered during the sweep was not killed")
	}

	started := false
	err := reg.start(&killGraceOutcome{}, func() (func(), error) {
		started = true
		return func() {}, nil
	})
	if err == nil || started {
		t.Fatalf("start after forced shutdown must be refused, err=%v started=%v", err, started)
	}

	// A removed entry is no longer killed.
	var reg2 processRegistry
	var o2 killGraceOutcome
	called := false
	if err := reg2.start(&o2, func() (func(), error) { return func() { called = true }, nil }); err != nil {
		t.Fatal(err)
	}
	reg2.remove(&o2)
	reg2.killAll()
	if called {
		t.Fatal("removed process must not be killed")
	}
}

// Review v0.9.9 (process, Codex round 2): output that merely looks like a
// t.Log header ("    worker.go:12: waiting...") and is cut off by an external
// kill is followed by no further event for that test, unlike a real t.Log
// line, which is followed by the test's own result. Such a line must still be
// treated as an external signal report.
func TestReviewV099SourcePrefixedPartialOutputBeforeKill(t *testing.T) {
	var out commandOutput
	_, _ = out.Write([]byte(
		`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
			`{"Action":"output","Package":"example.org/p","Test":"TestA","Output":"    worker.go:12: waiting...signal: killed\n"}` + "\n" +
			`{"Action":"output","Package":"example.org/p","Output":"FAIL\texample.org/p\t1.0s\n"}` + "\n" +
			`{"Action":"fail","Package":"example.org/p"}` + "\n",
	))
	out.finish()
	if !out.signalKilled {
		t.Fatal("signal report appended to unterminated source-prefixed output must be detected")
	}
	res := commandResult{
		failed:       out.failed,
		packages:     out.packages,
		startedPkgs:  out.startedPkgs,
		inflight:     out.inflightTests(),
		exitCode:     1,
		signalKilled: out.signalKilled && !out.crashed,
	}
	classifyCommandResult(&res, &exec.ExitError{}, &out, false, false, nil, 1)
	if res.kind != "error" || res.abnormalReason != "signal" {
		t.Fatalf("expected external signal (error/signal), got kind=%s reason=%s", res.kind, res.abnormalReason)
	}

	// Without a package result yet (stream cut off), flushing at the end of
	// the command must still resolve the pending report.
	var cut commandOutput
	_, _ = cut.Write([]byte(
		`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" +
			`{"Action":"output","Package":"example.org/p","Test":"TestA","Output":"    worker.go:12: waiting...signal: killed\n"}` + "\n",
	))
	cut.finish()
	cut.resolvePendingSignals()
	if !cut.signalKilled {
		t.Fatal("pending signal report must be resolved at the end of the output")
	}
}

// Gemini review: a t.Log line ending in "signal: killed" is an external-kill
// candidate only while nothing else happens in the package afterwards.
func TestReviewV099PendingSignalCandidateResolution(t *testing.T) {
	const logLine = `{"Action":"output","Package":"example.org/p","Test":"TestA","Output":"    a_test.go:9: exec: child: signal: killed\n"}` + "\n"
	cases := []struct {
		name, tail string
		want       bool
	}{
		{"cut_off_after_candidate", "", true},
		{"package_fails_right_after", `{"Action":"fail","Package":"example.org/p"}` + "\n", true},
		{"other_test_event_follows", `{"Action":"output","Package":"example.org/p","Test":"TestB","Output":"exit status 1\n"}` + "\n" + `{"Action":"fail","Package":"example.org/p"}` + "\n", false},
		{"same_test_event_follows", `{"Action":"fail","Package":"example.org/p","Test":"TestA"}` + "\n" + `{"Action":"fail","Package":"example.org/p"}` + "\n", false},
		{"package_passes", `{"Action":"pass","Package":"example.org/p"}` + "\n", false},
		{"package_skipped", `{"Action":"skip","Package":"example.org/p"}` + "\n", false},
		{"other_package_event_does_not_clear", `{"Action":"run","Package":"example.org/q","Test":"TestQ"}` + "\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out commandOutput
			_, _ = out.Write([]byte(`{"Action":"run","Package":"example.org/p","Test":"TestA"}` + "\n" + `{"Action":"run","Package":"example.org/p","Test":"TestB"}` + "\n" + logLine + tc.tail))
			out.finish()
			out.resolvePendingSignals()
			if out.signalKilled != tc.want {
				t.Fatalf("signalKilled = %t, want %t", out.signalKilled, tc.want)
			}
		})
	}
}
