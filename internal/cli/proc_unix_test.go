//go:build darwin || linux

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func assertOrphanReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("orphan child process %d survived after campaign finished", pid)
	}
}

func TestSIGTERMFlushesPartialJSONReport(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "targeted-mutation-go")
	buildCmd := exec.Command("go", "build", "-o", binPath, "../../cmd/targeted-mutation-go")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build targeted-mutation-go binary: %v\n%s", err, out)
	}

	projectDir := t.TempDir()
	marker := filepath.Join(projectDir, "replay.started")
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(projectDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("go.mod", "module example.org/sigtermjson\n\ngo 1.26.0\n")
	writeFile("calc.go", `package sigtermjson

func Score(a, b, c int) int {
	r := 0
	if a > 1 {
		r += 1
	}
	if b > 2 {
		r += 2
	}
	if c > 3 {
		r += 4
	}
	return r
}
`)
	writeFile("calc_test.go", `package sigtermjson

import (
	"os"
	"strconv"
	"testing"
	"time"
)

func TestScore(t *testing.T) {
	if os.Getenv("TMT_GO_MUTATION") != "" {
		_ = os.WriteFile(`+"`"+marker+"`"+`, []byte(strconv.Itoa(os.Getpid())), 0600)
		time.Sleep(15 * time.Second)
	}
	if Score(2, 3, 4) != 7 || Score(1, 2, 3) != 0 {
		t.Fatal("unexpected")
	}
}
`)

	cmd := exec.Command(binPath, "analyze", "--jobs", "1", "--timeout", "30s", "--kill-grace", "100ms", "--format", "json", ".")
	cmd.Dir = projectDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	killAll := func() {
		if data, err := os.ReadFile(marker); err == nil {
			if childPID, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && childPID > 1 {
				_ = syscall.Kill(-childPID, syscall.SIGKILL)
				_ = syscall.Kill(childPID, syscall.SIGKILL)
			}
		}
		if cmd.Process != nil && cmd.Process.Pid > 1 {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
		}
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("start binary: %v", err)
	}
	t.Cleanup(killAll)

	deadline := time.Now().Add(30 * time.Second)
	started := false
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(data)) != "" {
			started = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !started {
		killAll()
		_ = cmd.Wait()
		t.Fatalf("timed out waiting for mutation replay marker; stderr:\n%s", stderr.String())
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		killAll()
		_ = cmd.Wait()
		t.Fatalf("send SIGTERM: %v", err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-time.After(15 * time.Second):
		killAll()
		select {
		case <-waitCh:
		case <-time.After(3 * time.Second):
		}
		t.Fatalf("timed out waiting for process to exit after SIGTERM; stderr:\n%s", stderr.String())
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		t.Fatalf("expected exit code 3 on SIGTERM, got err=%v\nstderr:\n%s\nstdout:\n%s", waitErr, stderr.String(), stdout.String())
	}
	if exitErr.ExitCode() != 3 {
		t.Fatalf("expected exit code 3, got %d\nstderr:\n%s\nstdout:\n%s", exitErr.ExitCode(), stderr.String(), stdout.String())
	}
	if stdout.Len() == 0 {
		t.Fatalf("expected non-empty JSON report on stdout after SIGTERM; stderr:\n%s", stderr.String())
	}
	var payload struct {
		Evaluation  string `json:"evaluation"`
		Interrupted bool   `json:"interrupted"`
		Unevaluated int    `json:"unevaluated"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatalf("stdout after SIGTERM is not valid JSON: %v\nraw:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !payload.Interrupted {
		t.Errorf("expected interrupted=true, got %+v", payload)
	}
	if payload.Evaluation != "incomplete" {
		t.Errorf("expected evaluation=incomplete, got %+v", payload)
	}
	if payload.Unevaluated <= 0 {
		t.Errorf("expected unevaluated>0, got %+v", payload)
	}
}
