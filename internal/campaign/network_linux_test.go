//go:build linux

package campaign

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLinuxNetworkNonePrivateTmp(t *testing.T) {
	requireNetworkIsolation(t)
	linuxNetworkNoneMapBack.Lock()
	enabled := linuxNetworkNoneMapBack.privateTmp
	linuxNetworkNoneMapBack.Unlock()
	if !enabled {
		t.Skip("private /tmp unavailable")
	}
	marker, err := os.CreateTemp("/tmp", "tmt-host-")
	if err != nil {
		t.Fatal(err)
	}
	marker.Close()
	defer os.Remove(marker.Name())
	dir, err := os.MkdirTemp("/tmp", "tmt work-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	output := filepath.Join(dir, "output")
	env := append(cleanEnv(), "HOST_MARKER="+marker.Name())
	res := runCommandIsolated(t.Context(), 20*time.Second, time.Second, true, dir, env, "sh", "-c", `test ! -e "$HOST_MARKER" && echo child > "$HOST_MARKER" && echo kept > relative && ln relative "$1"`, "sh", output)
	if res.kind != "passed" {
		t.Fatalf("private tmp: %+v", res)
	}
	if b, err := os.ReadFile(marker.Name()); err != nil || len(b) != 0 {
		t.Fatalf("host marker: %q %v", b, err)
	}
	if b, err := os.ReadFile(output); err != nil || string(b) != "kept\n" {
		t.Fatalf("workspace: %q %v", b, err)
	}
}
