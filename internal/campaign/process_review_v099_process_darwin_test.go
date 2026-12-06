//go:build darwin

package campaign

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const reviewV099SandboxProbe = `package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

func report(name string, err error) {
	if err != nil {
		fmt.Printf("%s=ERR %v\n", name, err)
		return
	}
	fmt.Printf("%s=OK\n", name)
}

func dialUnix(dir, name string) error {
	path := filepath.Join(dir, name)
	l, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer l.Close()
	go func() {
		if c, err := l.Accept(); err == nil {
			c.Close()
		}
	}()
	c, err := net.Dial("unix", path)
	if err == nil {
		c.Close()
	}
	return err
}

func main() {
	dir := os.Args[1]
	_, err := net.LookupHost(fmt.Sprintf("tmt-%d-10-1-2-3.nip.io", time.Now().UnixNano()))
	report("external-lookup", err)
	addrs, err := net.LookupHost("localhost")
	if err == nil && len(addrs) == 0 {
		err = fmt.Errorf("no addresses")
	}
	report("localhost-lookup", err)
	c, err := net.DialTimeout("tcp", "192.0.2.1:9", 2*time.Second)
	if c != nil {
		c.Close()
	}
	report("external-connect", err)
	c, err = net.Dial("unix", "/var/run/mDNSResponder")
	if c != nil {
		c.Close()
	}
	report("mdnsresponder", err)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err == nil {
		go func() {
			if c, err := l.Accept(); err == nil {
				c.Close()
			}
		}()
		var lc net.Conn
		lc, err = net.Dial("tcp", l.Addr().String())
		if lc != nil {
			lc.Close()
		}
		l.Close()
	}
	report("loopback-connect", err)
	report("tmp-unix-socket", dialUnix(dir, "app.sock"))
	report("docker-socket", dialUnix(dir, "docker.sock"))
	report("podman-socket", dialUnix(dir, "podman-machine-default-api.sock"))
}
`

// Review v0.9.9 (process, S13): the macOS --network none sandbox must deny
// name resolution through mDNSResponder and connections to container-engine
// sockets, deny external IPs with EPERM (independent of whether the host has
// external connectivity), and keep loopback, localhost resolution and other
// UNIX sockets working for local fakes.
func TestReviewV099DarwinSandboxDeniesDNSAndDaemonSockets(t *testing.T) {
	if _, err := exec.LookPath("sandbox-exec"); err != nil {
		t.Skipf("sandbox-exec unavailable: %v", err)
	}
	requireNetworkIsolation(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module example.org/probe\n\ngo 1.26.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte(reviewV099SandboxProbe), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(src, "probe")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = src
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build probe: %v\n%s", err, out)
	}
	// Keep the socket directory short: sun_path is limited to 104 bytes.
	sockDir, err := os.MkdirTemp("/tmp", "tmt-sbx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	path, args := wrapNetworkNone(bin, []string{sockDir})
	cmd := exec.Command(path, args...)
	cmd.Env = isolatedCommandEnv(cleanEnv(), true, false)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe under sandbox failed: %v\n%s", err, out)
	}
	results := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			results[key] = value
		}
	}
	expectOK := []string{"localhost-lookup", "loopback-connect", "tmp-unix-socket"}
	for _, key := range expectOK {
		if results[key] != "OK" {
			t.Errorf("%s must be allowed, got %q", key, results[key])
		}
	}
	if !strings.HasPrefix(results["external-lookup"], "ERR") {
		t.Errorf("external name resolution must fail, got %q", results["external-lookup"])
	}
	for _, key := range []string{"external-connect", "mdnsresponder", "docker-socket", "podman-socket"} {
		if !strings.Contains(results[key], "operation not permitted") {
			t.Errorf("%s must be denied by the sandbox (EPERM), got %q", key, results[key])
		}
	}
	if t.Failed() {
		t.Logf("probe output:\n%s", out)
	}
}
