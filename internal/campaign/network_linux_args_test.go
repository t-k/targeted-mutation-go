package campaign

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestLinuxNetworkNoneArgs(t *testing.T) {
	for _, back := range []bool{false, true} {
		for _, private := range []bool{false, true} {
			tail := []string{"/tmp/a b/test", "$x", "; exit 1", ""}
			a := linuxNetworkNoneArgs("/bin/unshare", 123, 456, back, private, tail[0], tail[1:])
			prefix := []string{"--user", "--map-root-user", "--net"}
			if private {
				prefix = append(prefix, "--mount")
			}
			prefix = append(prefix, "--", "sh", "-c")
			if len(a) != len(prefix)+2+len(tail) || !slices.Equal(a[:len(prefix)], prefix) || !slices.Equal(a[len(prefix)+2:], tail) {
				t.Fatalf("argv: %q", a)
			}
			script := a[len(prefix)]
			end := `exec "$@"`
			zero := "sh"
			if back {
				end = `exec "$0" --user --map-user=123 --map-group=456 -- "$@"`
				zero = "/bin/unshare"
			}
			if !strings.HasPrefix(script, "ip link set lo up && ") || !strings.HasSuffix(script, end) || strings.Contains(script, "mount -t tmpfs") != private || a[len(prefix)+1] != zero {
				t.Fatalf("wrapper: %q", a)
			}
		}
	}
}

func TestLinuxMountFallback(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
	for _, tc := range []struct {
		ip         string
		probe, run bool
	}{
		{"true", true, false}, {"true", false, true}, {"false", false, false},
	} {
		args := []string{"%s", "one run"}
		a := linuxNetworkNoneArgs("unshare", 0, 0, false, true, "printf", args)
		if tc.probe {
			a = linuxNamespaceArgs("unshare", 0, 0, false, true, true, "printf", args)
		}
		script := "ip() { " + tc.ip + "; }; mount() { return 1; }; " + a[7]
		out, err := exec.Command("sh", append([]string{"-c", script}, a[8:]...)...).CombinedOutput()
		if (err == nil) != tc.run || (tc.run && string(out) != "one run") || (!tc.run && len(out) != 0) {
			t.Fatalf("%+v: %q %v", tc, out, err)
		}
	}
	// Model the covered mount and the original fd in separate directories.
	for _, tc := range []struct {
		name, path, bind, undo, want string
		ok                           bool
	}{
		{"bind failure", "view//tools/bin", "false", "true", "mount bind undo run", true},
		{"undo failure", "view/tools/bin", "false", "false", "mount bind undo ", false},
		{"direct file", "view/tool", "true", "true", "mount undo run", true},
		{"tmp root", "view", "true", "true", "mount undo run", true},
		{"path directory", "view/tools/bin", "true", "true", "mount bind run", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fixture(t, dir, "host/tools/bin/tool", "")
			fixture(t, dir, "host/tool", "")
			if err := os.Mkdir(dir+"/view", 0700); err != nil {
				t.Fatal(err)
			}
			a := linuxNetworkNoneArgs("unshare", 0, 0, false, true, "printf", []string{"run"})
			body := strings.NewReplacer("/tmp", "view", "/proc/self/fd/9", "host").Replace(a[7])
			script := `exec 3>&1
ip() { :; }
mount() {
 if [ "$1" = -t ]; then printf 'mount ' >&3; return 0; fi
 printf 'bind ' >&3; ` + tc.bind + `
}
umount() { [ "$*" = "-l view" ] || exit 2; printf 'undo ' >&3; ` + tc.undo + `; }
` + body
			cmd := exec.Command("sh", append([]string{"-c", script}, a[8:]...)...)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=/bin:" + tc.path + ":/usr/bin"}
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.ok || string(out) != tc.want {
				t.Fatalf("%q %v", out, err)
			}
		})
	}

}

func TestLinuxPrivateTmpPaths(t *testing.T) {
	for _, part := range []string{`[ ! -L /tmp ]`, `cd -P -- "$PWD"`, `--no-canonicalize --rbind`, `"$0"`, `"$GOWORK"`, `"$GOENV"`, `"$XDG_CACHE_HOME"`} {
		if !strings.Contains(linuxPrivateTmp, part) {
			t.Errorf("missing %s", part)
		}
	}
}
