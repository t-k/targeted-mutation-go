package campaign

import (
	"os/exec"
	"testing"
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
		{"t.Log continuation line", "        child: signal: killed\n", false},
		{"tab indented log", "\tchild: signal: interrupt\n", false},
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
