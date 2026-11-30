package campaign

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDogfoodV083TestEnvPICT(t *testing.T) {
	type row struct {
		name             string
		rapidEnvState    string
		caseMode         string
		envPath          string
		overrideProvided string
	}
	// Generated from docs.local/coverage-ledger/v0.8.3/v083.pict + v083.seed.tsv (18 rows).
	rows := []row{
		{"unset-sensitive-test_env-none", "unset", "sensitive", "test_env", "none"},
		{"unset-sensitive-binary_env-none", "unset", "sensitive", "binary_env", "none"},
		{"unset-sensitive-clean_env-none", "unset", "sensitive", "clean_env", "none"},
		{"false-sensitive-test_env-none", "false", "sensitive", "test_env", "none"},
		{"empty-sensitive-test_env-none", "empty", "sensitive", "test_env", "none"},
		{"lowercase-sensitive-test_env-none", "lowercase_key", "sensitive", "test_env", "none"},
		{"lowercase-insensitive-test_env-none", "lowercase_key", "insensitive", "test_env", "none"},
		{"unset-sensitive-test_env-rapid_false", "unset", "sensitive", "test_env", "rapid_false"},
		{"true-insensitive-binary_env-none", "true", "insensitive", "binary_env", "none"},
		{"empty-insensitive-binary_env-rapid_false", "empty", "insensitive", "binary_env", "rapid_false"},
		{"false-insensitive-binary_env-rapid_false", "false", "insensitive", "binary_env", "rapid_false"},
		{"empty-insensitive-clean_env-rapid_false", "empty", "insensitive", "clean_env", "rapid_false"},
		{"lowercase-insensitive-binary_env-rapid_false", "lowercase_key", "insensitive", "binary_env", "rapid_false"},
		{"true-sensitive-test_env-rapid_false", "true", "sensitive", "test_env", "rapid_false"},
		{"false-insensitive-clean_env-none", "false", "insensitive", "clean_env", "none"},
		{"true-sensitive-clean_env-none", "true", "sensitive", "clean_env", "none"},
		{"lowercase-insensitive-clean_env-none", "lowercase_key", "insensitive", "clean_env", "none"},
		{"unset-insensitive-binary_env-rapid_false", "unset", "insensitive", "binary_env", "rapid_false"},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			base := []string{"PATH=/usr/bin", "TMT_GO_TRACE=/old/trace"}
			switch tc.rapidEnvState {
			case "unset":
			case "true":
				base = append(base, "RAPID_NOFAILFILE=true")
			case "false":
				base = append(base, "RAPID_NOFAILFILE=false")
			case "empty":
				base = append(base, "RAPID_NOFAILFILE=")
			case "lowercase_key":
				base = append(base, "rapid_nofailfile=false")
			default:
				t.Fatalf("unknown rapidEnvState %q", tc.rapidEnvState)
			}

			caseInsensitive := tc.caseMode == "insensitive"
			var overrides []string
			if tc.overrideProvided == "rapid_false" {
				overrides = append(overrides, "RAPID_NOFAILFILE=false")
			}

			var got []string
			switch tc.envPath {
			case "clean_env":
				got = cleanEnvFrom(base, caseInsensitive, overrides...)
			case "test_env":
				got = testEnvFrom(base, caseInsensitive, overrides...)
			case "binary_env":
				binOverrides := append([]string{"PATH=/go/bin:/usr/bin", "TMT_GO_TRACE=/tmp/t", "TMT_GO_MUTATION=0:1:0:false"}, overrides...)
				got = testEnvFrom(base, caseInsensitive, binOverrides...)
			default:
				t.Fatalf("unknown envPath %q", tc.envPath)
			}

			// Determine expected RAPID_NOFAILFILE entries.
			var rapidEntries []string
			for _, e := range got {
				k, _, _ := strings.Cut(e, "=")
				if strings.EqualFold(k, rapidNoFailFileEnv) {
					rapidEntries = append(rapidEntries, e)
				}
			}

			switch {
			case tc.overrideProvided == "rapid_false":
				// Explicit override always wins and never triggers default injection.
				if !slices.Contains(rapidEntries, "RAPID_NOFAILFILE=false") {
					t.Fatalf("expected override RAPID_NOFAILFILE=false, got %v", rapidEntries)
				}
				if slices.Contains(rapidEntries, "RAPID_NOFAILFILE=true") {
					t.Fatalf("default RAPID_NOFAILFILE=true must not be injected when overridden: %v", rapidEntries)
				}
				if caseInsensitive && len(rapidEntries) != 1 {
					t.Fatalf("case-insensitive override should replace existing key, got %v", rapidEntries)
				}
			case tc.envPath == "clean_env":
				// cleanEnv must never inject RAPID_NOFAILFILE=true on its own.
				if tc.rapidEnvState == "unset" && len(rapidEntries) != 0 {
					t.Fatalf("cleanEnv must not inject RAPID_NOFAILFILE when unset, got %v", rapidEntries)
				}
				if tc.rapidEnvState == "false" && !slices.Equal(rapidEntries, []string{"RAPID_NOFAILFILE=false"}) {
					t.Fatalf("cleanEnv must preserve RAPID_NOFAILFILE=false, got %v", rapidEntries)
				}
				if tc.rapidEnvState == "true" && !slices.Equal(rapidEntries, []string{"RAPID_NOFAILFILE=true"}) {
					t.Fatalf("cleanEnv must preserve RAPID_NOFAILFILE=true, got %v", rapidEntries)
				}
				if tc.rapidEnvState == "lowercase_key" && !slices.Equal(rapidEntries, []string{"rapid_nofailfile=false"}) {
					t.Fatalf("cleanEnv must preserve lowercase key, got %v", rapidEntries)
				}
			default:
				// test_env / binary_env: inject RAPID_NOFAILFILE=true iff unset (respecting case mode).
				switch tc.rapidEnvState {
				case "unset":
					if !slices.Equal(rapidEntries, []string{"RAPID_NOFAILFILE=true"}) {
						t.Fatalf("expected default RAPID_NOFAILFILE=true, got %v", rapidEntries)
					}
				case "true":
					if !slices.Equal(rapidEntries, []string{"RAPID_NOFAILFILE=true"}) {
						t.Fatalf("expected preserved RAPID_NOFAILFILE=true, got %v", rapidEntries)
					}
				case "false":
					if !slices.Equal(rapidEntries, []string{"RAPID_NOFAILFILE=false"}) {
						t.Fatalf("expected preserved RAPID_NOFAILFILE=false, got %v", rapidEntries)
					}
				case "empty":
					if !slices.Equal(rapidEntries, []string{"RAPID_NOFAILFILE="}) {
						t.Fatalf("expected preserved empty RAPID_NOFAILFILE=, got %v", rapidEntries)
					}
				case "lowercase_key":
					if caseInsensitive {
						if !slices.Equal(rapidEntries, []string{"rapid_nofailfile=false"}) {
							t.Fatalf("case-insensitive mode must respect rapid_nofailfile=false, got %v", rapidEntries)
						}
					} else {
						if !slices.Contains(rapidEntries, "rapid_nofailfile=false") || !slices.Contains(rapidEntries, "RAPID_NOFAILFILE=true") {
							t.Fatalf("case-sensitive mode must inject RAPID_NOFAILFILE=true alongside lowercase key, got %v", rapidEntries)
						}
					}
				}
			}
		})
	}
}

func TestDogfoodV083RapidNoFailFileDefaultAndOverride(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	setupRepo := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		fixture(t, dir, "go.mod", "module example.org/rapidlike\n\ngo 1.26.0\n")
		fixture(t, dir, "clamp.go", "package rapidlike\nfunc Valid(x int) bool { return x >= 1 }\n")
		// Simulates pgregory.net/rapid's RAPID_NOFAILFILE behavior: writes testdata/rapid/*.fail on failure unless RAPID_NOFAILFILE=true.
		fixture(t, dir, "clamp_test.go", `package rapidlike
import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)
func TestPropertyValid(t *testing.T) {
	if !Valid(1) || Valid(0) {
		noFail, _ := strconv.ParseBool(os.Getenv("RAPID_NOFAILFILE"))
		if !noFail {
			failDir := filepath.Join("testdata", "rapid", t.Name())
			if err := os.MkdirAll(failDir, 0o755); err == nil {
				_ = os.WriteFile(filepath.Join(failDir, "case.fail"), []byte("seed=1\n"), 0o600)
			}
		}
		t.Fatal("property violated")
	}
}
`)
		runGit := func(args ...string) {
			cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
		}
		runGit("init")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test")
		runGit("config", "commit.gpgsign", "false")
		runGit("add", ".")
		runGit("commit", "-m", "init")
		return dir
	}

	t.Run("default injects RAPID_NOFAILFILE=true and keeps working tree clean", func(t *testing.T) {
		// Ensure RAPID_NOFAILFILE is unset in the test process environment.
		if prev, ok := os.LookupEnv("RAPID_NOFAILFILE"); ok {
			t.Cleanup(func() { _ = os.Setenv("RAPID_NOFAILFILE", prev) })
			if err := os.Unsetenv("RAPID_NOFAILFILE"); err != nil {
				t.Fatal(err)
			}
		}

		dir := setupRepo(t)
		var warn bytes.Buffer
		report, err := Run(t.Context(), Config{
			Dir:      dir,
			Patterns: []string{"."},
			Jobs:     1,
			Timeout:  15 * time.Second,
			Warn:     &warn,
		})
		if err != nil {
			t.Fatal(err)
		}
		if report.Killed == 0 {
			t.Fatalf("expected mutants to be killed, got report=%+v", report)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "testdata", "rapid")); !os.IsNotExist(statErr) {
			t.Fatalf("expected no testdata/rapid directory to be created, statErr=%v", statErr)
		}
		if strings.Contains(warn.String(), "working-tree file(s)") {
			t.Fatalf("expected no dirty working-tree warning, got %q", warn.String())
		}
	})

	t.Run("explicit RAPID_NOFAILFILE=false is respected", func(t *testing.T) {
		t.Setenv("RAPID_NOFAILFILE", "false")

		dir := setupRepo(t)
		var warn bytes.Buffer
		report, err := Run(t.Context(), Config{
			Dir:      dir,
			Patterns: []string{"."},
			Jobs:     1,
			Timeout:  15 * time.Second,
			Warn:     &warn,
		})
		if err != nil {
			t.Fatal(err)
		}
		if report.Killed == 0 {
			t.Fatalf("expected mutants to be killed, got report=%+v", report)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "testdata", "rapid", "TestPropertyValid", "case.fail")); statErr != nil {
			t.Fatalf("expected rapid fail file when RAPID_NOFAILFILE=false, statErr=%v", statErr)
		}
		if !strings.Contains(warn.String(), "testdata/rapid/TestPropertyValid/case.fail") {
			t.Fatalf("expected dirty working-tree warning mentioning rapid fail file, got %q", warn.String())
		}
	})

	t.Run("source-only path also injects RAPID_NOFAILFILE=true by default", func(t *testing.T) {
		if prev, ok := os.LookupEnv("RAPID_NOFAILFILE"); ok {
			t.Cleanup(func() { _ = os.Setenv("RAPID_NOFAILFILE", prev) })
			if err := os.Unsetenv("RAPID_NOFAILFILE"); err != nil {
				t.Fatal(err)
			}
		}

		dir := setupRepo(t)
		var warn bytes.Buffer
		report, err := Run(t.Context(), Config{
			Dir:        dir,
			Patterns:   []string{"."},
			Jobs:       1,
			Timeout:    15 * time.Second,
			SourceOnly: true,
			Warn:       &warn,
		})
		if err != nil {
			t.Fatal(err)
		}
		if report.Killed == 0 {
			t.Fatalf("expected source mutants to be killed, got report=%+v", report)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "testdata", "rapid")); !os.IsNotExist(statErr) {
			t.Fatalf("expected no testdata/rapid directory under --source-only, statErr=%v", statErr)
		}
		if strings.Contains(warn.String(), "working-tree file(s)") {
			t.Fatalf("expected no dirty working-tree warning under --source-only, got %q", warn.String())
		}
	})
}

func TestDogfoodV083BinaryEnvDirect(t *testing.T) {
	t.Run("unset injects RAPID_NOFAILFILE=true", func(t *testing.T) {
		if prev, ok := os.LookupEnv("RAPID_NOFAILFILE"); ok {
			t.Cleanup(func() { _ = os.Setenv("RAPID_NOFAILFILE", prev) })
			if err := os.Unsetenv("RAPID_NOFAILFILE"); err != nil {
				t.Fatal(err)
			}
		}
		got := binaryEnv(goEnvironment{GOROOT: "/go"}, "/tmp/t", "0:1:0:false")
		if !slices.Contains(got, "RAPID_NOFAILFILE=true") {
			t.Fatalf("expected binaryEnv to inject RAPID_NOFAILFILE=true, got %v", got)
		}
	})

	t.Run("explicit false is preserved", func(t *testing.T) {
		t.Setenv("RAPID_NOFAILFILE", "false")
		got := binaryEnv(goEnvironment{GOROOT: "/go"}, "/tmp/t", "0:1:0:false")
		if !slices.Contains(got, "RAPID_NOFAILFILE=false") {
			t.Fatalf("expected binaryEnv to preserve RAPID_NOFAILFILE=false, got %v", got)
		}
		if slices.Contains(got, "RAPID_NOFAILFILE=true") {
			t.Fatalf("binaryEnv must not inject RAPID_NOFAILFILE=true when explicitly false: %v", got)
		}
	})
}
