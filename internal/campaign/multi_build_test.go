package campaign

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMultiBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell wrapper to count builds")
	}
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	var serial []string
	for _, mode := range []string{"serial", "parallel", "version", "versions", "versionCollision", "caseCollision", "collision", "missing", "broken"} {
		t.Run(mode, func(t *testing.T) {
			dir, tools := t.TempDir(), t.TempDir()
			fixture(t, dir, "go.mod", "module example.org/m\n\ngo 1.23\n")
			fixture(t, dir, "shared/shared.go", "package shared\nfunc Big(x int) bool { return x > 5 }\n")
			a, b := "a", "b"
			switch mode {
			case "version":
				a, b = "foo/v2", "bar"
			case "versions":
				a, b = "x/v2", "y/v2"
			case "versionCollision":
				a, b = "foo/v2", "bar/foo"
			case "caseCollision":
				a, b = "x/Foo", "y/foo"
			case "collision":
				a, b = "x/foo", "y/foo"
			}
			for _, p := range []string{a, b} {
				fixture(t, dir, p+"/main_test.go", `package consumer
import ("testing"; "example.org/m/shared")
func TestBig(t *testing.T) { if shared.Big(5) || !shared.Big(6) { t.Fatal("wrong") } }
`)
			}
			log := filepath.Join(tools, "calls")
			fixture(t, tools, "go", fmt.Sprintf(`#!/bin/sh
if [ "$1" = test ] && [ "$2" = -c ]; then
 echo "$*" >> "%s"
 case "$*" in
 *"example.org/m/a example.org/m/b"*) if [ "%s" = missing ]; then exit 0; fi ;;
 esac
 case "$*" in
 *example.org/m/b*) if [ "%s" = broken ]; then shift 2; exec "%s" test -c -gcflags=example.org/m/b=-invalidflag "$@"; fi ;;
 esac
fi
exec "%s" "$@"
`, log, mode, mode, realGo, realGo))
			if err := os.Chmod(filepath.Join(tools, "go"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", tools+string(os.PathListSeparator)+os.Getenv("PATH"))
			jobs := 2
			if mode == "serial" {
				jobs = 1
			}
			r, err := Run(t.Context(), Config{Dir: dir, Patterns: []string{"./shared"}, TestPatterns: []string{"./" + a, "./" + b}, Jobs: jobs, Timeout: time.Minute, KilledFindings: true})
			data, e := os.ReadFile(log)
			if e != nil {
				t.Fatalf("%v; campaign: %v", e, err)
			}
			calls := strings.Split(strings.TrimSpace(string(data)), "\n")
			want := 1
			switch mode {
			case "collision", "versionCollision", "caseCollision":
				want = 2
			case "broken", "missing":
				want = 3
			}
			if len(calls) != want || (want != 2 && (!strings.Contains(calls[0], "example.org/m/"+a) || !strings.Contains(calls[0], "example.org/m/"+b) || !strings.Contains(calls[0], fmt.Sprintf("-p=%d ", min(jobs, runtime.GOMAXPROCS(0)))))) {
				t.Errorf("unexpected builds: %s", data)
			}
			if mode == "broken" {
				f := r.BaselineFailure
				if err == nil || r.Evaluation != "baseline-failed" || f == nil || f.Phase != "instrumented" || f.Kind != "build-error" || len(f.Packages) != 2 || f.Packages[1].Status != "passed" || f.Packages[0].Package != "example.org/m/b" || f.Packages[0].Status != "build-error" || !strings.Contains(f.Packages[0].Detail, "invalidflag") {
					t.Fatalf("%+v, %v", f, err)
				}
				return
			}
			if err != nil || r.Killed == 0 || r.Builds != 2 {
				t.Fatalf("%+v, %v", r, err)
			}
			var results []string
			for _, f := range r.Findings {
				results = append(results, fmt.Sprint(f.Mutation, f.Status, f.Tests))
			}
			if mode == "serial" {
				serial = results
			} else if a == "a" && serial != nil && !slices.Equal(serial, results) {
				t.Errorf("%v vs %v", serial, results)
			}
		})
	}
}

func TestBuildTogetherSkipped(t *testing.T) {
	for _, s := range []*session{
		{virtualDirs: map[string]string{"x": "y"}},
		{early: &earlyBuild{}},
	} {
		s.consumers = []consumer{{pkg: "a"}, {pkg: "b"}}
		s.scratch = t.TempDir()
		t.Setenv("PATH", s.scratch)
		if runtime.GOOS == "windows" {
			t.Skip("requires sh")
		}
		fixture(t, s.scratch, "go", "#!/bin/sh\necho called > \"$0.called\"\n")
		tool := filepath.Join(s.scratch, "go")
		if err := os.Chmod(tool, 0700); err != nil {
			t.Fatal(err)
		}
		s.buildTogether(t.Context())
		if _, err := os.Stat(tool + ".called"); !os.IsNotExist(err) {
			t.Fatalf("unexpected batch attempt: %v", err)
		}
	}
}

func TestGoTestBinaryName(t *testing.T) {
	for pkg, want := range map[string]string{"foo/v2": "foo.test", "m/v2/v3": "v2.test", "m/v10": "m.test", "m/v1": "v1.test", "m/v02": "v02.test", "v2": "", "./v2": "", "/v2": ""} {
		if want != "" {
			want += exeSuffix()
		}
		if got := goTestBinaryName(pkg); got != want {
			t.Errorf("%s: got %q, want %q", pkg, got, want)
		}
	}
}
