package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

func TestOutputPathCollisions(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "shared_test.go")
	flags := []string{"--baseline", "--write-baseline", "--checkpoint", "--json-out", "--jsonl-out", "--markdown-out", "--sarif-out", "--emit-todos", "--out"}
	reject := func(a, b, left, right string) {
		t.Helper()
		cmd := "analyze"
		if b == "--out" {
			cmd = "baseline"
		}
		var stderr bytes.Buffer
		code := executeWithRunner(t.Context(), []string{cmd, "--no-config", a, left, b, right}, nil, io.Discard, &stderr, func(context.Context, campaign.Config) (campaign.Report, error) {
			t.Fatal("ran despite collision", a, b)
			return campaign.Report{}, nil
		})
		if code != 1 || !strings.Contains(stderr.String(), a) || !strings.Contains(stderr.String(), b) {
			t.Errorf("%s %s: code %d, %s", a, b, code, &stderr)
		}
	}
	for i, a := range flags {
		for _, b := range flags[i+1:] {
			if a == "--baseline" && (b == "--write-baseline" || b == "--out") {
				continue
			}
			reject(a, b, file, dir+"/./shared_test.go")
		}
	}
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, link); err == nil {
		reject("--checkpoint", "--json-out", file, filepath.Join(link, filepath.Base(file)))
	}
	child := filepath.Join(dir, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(t.TempDir(), "child-link")
	if err := os.Symlink(child, link); err == nil {
		alias := link + "/../shared_test.go"
		reject("--checkpoint", "--json-out", alias, file)
		reject("--checkpoint", "--json-out", file, alias)
	}
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(dir, "hard")
	if err := os.Link(file, hard); err == nil {
		reject("--checkpoint", "--json-out", file, hard)
	}
	if data, _ := os.ReadFile(file); string(data) != "keep" {
		t.Fatal("input changed")
	}
}

func TestReportFileOutputs(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	formats := []string{"json", "jsonl", "sarif", "markdown"}
	args := []string{"analyze", "--no-config", "--dir", dir}
	for _, format := range formats {
		args = append(args, "--"+format+"-out", filepath.Join(dir, format))
	}
	var stderr bytes.Buffer
	code := executeWithRunner(t.Context(), args, nil, io.Discard, &stderr, func(_ context.Context, cfg campaign.Config) (campaign.Report, error) {
		for _, format := range formats {
			if !slices.Contains(cfg.ExcludeCheckpointPaths, filepath.Join(dir, format)) {
				t.Error("missing exclusion", format)
			}
		}
		return evaluatedReport("ok"), nil
	})
	if code != 0 {
		t.Fatalf("%d %s", code, &stderr)
	}
	for _, format := range formats {
		data, err := os.ReadFile(filepath.Join(dir, format))
		if err != nil {
			t.Fatal(err)
		}
		checkRendered(t, format, data)
	}
}

func TestBaselineUpdateAndOutputCollision(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "baseline.json")
	run := func(_ context.Context, cfg campaign.Config) (campaign.Report, error) {
		return evaluatedReport("ok"), nil
	}
	args := []string{"analyze", "--no-config", "--dir", dir, "--write-baseline", path}
	for _, extra := range [][]string{nil, {"--baseline", path}} {
		var stderr bytes.Buffer
		if code := executeWithRunner(t.Context(), append(args, extra...), nil, io.Discard, &stderr, run); code != 0 {
			t.Fatalf("update returned %d: %s", code, &stderr)
		}
	}
	var stderr bytes.Buffer
	if code := executeWithRunner(t.Context(), append(args, "--baseline", path, "--json-out", path), nil, io.Discard, &stderr, run); code != 1 || !strings.Contains(stderr.String(), "--json-out") {
		t.Fatal(code, &stderr)
	}
}

func TestBaselineOutputAliases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "baseline.json")
	var stderr bytes.Buffer
	args := []string{"baseline", "--no-config", "--dir", dir, "--out", path, "--write-baseline", path}
	code := executeWithRunner(t.Context(), args, nil, io.Discard, &stderr, func(context.Context, campaign.Config) (campaign.Report, error) {
		return evaluatedReport("ok"), nil
	})
	if _, err := os.Stat(path); code != 0 || err != nil {
		t.Fatalf("exit %d, %v: %s", code, err, &stderr)
	}
}

func checkRejectedReport(t *testing.T, path string) {
	t.Helper()
	var stderr bytes.Buffer
	code := executeWithRunner(t.Context(), []string{"analyze", "--no-config", "--json-out", path}, nil, io.Discard, &stderr, func(context.Context, campaign.Config) (campaign.Report, error) {
		t.Fatal("campaign started with invalid report destination", path)
		return campaign.Report{}, nil
	})
	if code != 1 || !strings.Contains(stderr.String(), "--json-out") {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	file := reportFile{format: "json", path: &path}
	file.parent, _ = os.Stat(filepath.Dir(path))
	file.initial, _ = os.Lstat(path)
	if err := file.write(func(io.Writer, string) error {
		t.Fatal("rendered to invalid destination", path)
		return nil
	}); err == nil {
		t.Fatal("published to invalid destination", path)
	}
}

func TestReportFileRejectsUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	t.Run("directory", func(t *testing.T) { checkRejectedReport(t, dir) })
	t.Run("missing parent", func(t *testing.T) { checkRejectedReport(t, filepath.Join(dir, "missing", "file")) })
	t.Run("device", func(t *testing.T) { checkRejectedReport(t, os.DevNull) })
	t.Run("symlink", func(t *testing.T) {
		link := filepath.Join(dir, "link")
		target := filepath.Join(dir, "target")
		if err := os.Symlink(target, link); err != nil {
			t.Skip(err)
		}
		checkRejectedReport(t, link)
		if err := os.WriteFile(target, nil, 0600); err != nil {
			t.Fatal(err)
		}
		checkRejectedReport(t, link)
	})
}

func TestReportFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	dir := t.TempDir()
	reference := filepath.Join(dir, "reference")
	if err := os.WriteFile(reference, nil, 0644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(reference)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "report")
	for i, want := range []os.FileMode{info.Mode().Perm(), 0660, 0400} {
		if i > 0 {
			if err := os.Chmod(path, want); err != nil {
				t.Fatal(err)
			}
		}
		file := reportFile{format: "json", path: &path}
		if err := validatePaths([]namedPath{{flag: "--json-out", path: &path, report: &file}}, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := file.write(func(w io.Writer, _ string) error {
			_, err := io.WriteString(w, "report")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		got, err := os.Stat(path)
		if err != nil || got.Mode().Perm() != want {
			t.Errorf("want mode %o, got %v, %v", want, got, err)
		}
	}
}

func TestReportFileResolvedParent(t *testing.T) {
	dir := t.TempDir()
	child := filepath.Join(dir, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(child, link); err != nil {
		t.Skip(err)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	args := []string{"analyze", "--no-config", "--dir", dir, "--checkpoint", link + "/../cp", "--json-out", link + "/../report"}
	code := executeWithRunner(t.Context(), args, nil, io.Discard, &stderr, func(_ context.Context, cfg campaign.Config) (campaign.Report, error) {
		if cfg.Checkpoint != filepath.Join(real, "cp") || !slices.Contains(cfg.ExcludeCheckpointPaths, filepath.Join(real, "report")) {
			t.Errorf("inconsistent destinations: %q %q", cfg.Checkpoint, cfg.ExcludeCheckpointPaths)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		return evaluatedReport("ok"), nil
	})
	if _, err := os.Stat(filepath.Join(real, "report")); err != nil || code != 0 {
		t.Fatalf("exit %d: %s, %v", code, &stderr, err)
	}
}

func TestOutputPathCaseSensitivity(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "probe"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "PROBE"))
	fold := err == nil
	args := []string{"analyze", "--no-config", "--dir", dir, "--checkpoint", filepath.Join(dir, "cp"), "--json-out", filepath.Join(dir, "CP")}
	var stderr bytes.Buffer
	ran := false
	code := executeWithRunner(t.Context(), args, nil, io.Discard, &stderr, func(context.Context, campaign.Config) (campaign.Report, error) {
		ran = true
		return evaluatedReport("ok"), nil
	})
	if ran == fold || fold && (code != 1 || !strings.Contains(stderr.String(), "--checkpoint")) || !fold && code != 0 {
		t.Fatalf("case-insensitive=%t, ran=%t, exit %d: %s", fold, ran, code, &stderr)
	}
}

func TestReportFileParentSwap(t *testing.T) {
	dir := t.TempDir()
	state, reports := filepath.Join(dir, "state"), filepath.Join(dir, "reports")
	for _, parent := range []string{state, reports} {
		if err := os.Mkdir(parent, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cp := filepath.Join(state, "result")
	if err := os.WriteFile(cp, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	code := executeWithRunner(t.Context(), []string{"analyze", "--dir", dir, "--checkpoint", cp, "--json-out", filepath.Join(reports, "result")}, nil, io.Discard, &stderr, func(context.Context, campaign.Config) (campaign.Report, error) {
		if err := os.Rename(reports, reports+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(state, reports); err != nil {
			t.Skip(err)
		}
		return evaluatedReport("ok"), nil
	})
	if data, err := os.ReadFile(cp); err != nil || string(data) != "keep" || code != 1 || !strings.Contains(stderr.String(), "--json-out") {
		t.Fatalf("code %d, checkpoint %q, %v: %s", code, data, err, &stderr)
	}
}

func TestOutputPathImplicitInputs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMT_CACHE_DIR", t.TempDir())
	cache, err := cachedReportPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, ".tmt.toml")
	if err := os.WriteFile(config, []byte("# keep\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{cache, config} {
		var stderr bytes.Buffer
		code := executeWithRunner(t.Context(), []string{"analyze", "--dir", dir, "--markdown-out", path}, nil, io.Discard, &stderr, func(context.Context, campaign.Config) (campaign.Report, error) {
			t.Errorf("ran despite collision with %s", path)
			return evaluatedReport("ok"), nil
		})
		if code != 1 || !strings.Contains(stderr.String(), "--markdown-out") {
			t.Error(path, code, &stderr)
		}
	}
}

func TestReportFileStaleWarning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	code := executeWithRunner(t.Context(), []string{"analyze", "--dir", dir, "--sarif-out", path}, nil, io.Discard, &stderr, func(context.Context, campaign.Config) (campaign.Report, error) {
		return campaign.Report{}, io.ErrUnexpectedEOF
	})
	if code != 1 || !strings.Contains(stderr.String(), "--sarif-out") || !strings.Contains(stderr.String(), "previous") {
		t.Error(code, &stderr)
	}
}

func TestReportFileNormalization(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "caf\u00e9"), filepath.Join(dir, "cafe\u0301")
	if err := os.WriteFile(a, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b); os.IsNotExist(err) {
		t.Skip("filesystem distinguishes normalizations")
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	code := executeWithRunner(t.Context(), []string{"analyze", "--dir", dir, "--json-out", a, "--markdown-out", b}, nil, io.Discard, &stderr, func(context.Context, campaign.Config) (campaign.Report, error) {
		return evaluatedReport("ok"), nil
	})
	if code != 1 || !strings.Contains(stderr.String(), "--markdown-out") {
		t.Error(code, &stderr)
	}
	if data, err := os.ReadFile(a); err == nil && !strings.HasPrefix(string(data), "{") {
		t.Error("first output overwritten")
	}
}

func TestOutputPathReadOnlyCase(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0555); err != nil {
		t.Skip(err)
	}
	defer os.Chmod(dir, 0700)
	a, b := filepath.Join(dir, "foo"), filepath.Join(dir, "FOO")
	if _, err := caseAlias(a, b); err != nil {
		t.Fatal(err)
	}
}

func TestReportFileStandardStreams(t *testing.T) {
	for _, stream := range []string{"stdout", "stderr"} {
		t.Run(stream, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "redirect")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			var out, errOut io.Writer = io.Discard, io.Discard
			if stream == "stdout" {
				out = file
			} else {
				errOut = file
			}
			code := executeWithRunner(t.Context(), []string{"analyze", "--no-config", "--format", "json", "--markdown-out", file.Name()}, nil, out, errOut, func(context.Context, campaign.Config) (campaign.Report, error) {
				t.Fatal("ran despite stream conflict")
				return campaign.Report{}, nil
			})
			if code != 1 {
				t.Fatal(code)
			}
		})
	}
}

func TestReportFileConcurrentCreation(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, "report")
		if deleted {
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		f := reportFile{format: "json", path: &path}
		if err := validatePaths([]namedPath{{flag: "--json-out", path: &path, report: &f}}, nil, nil); err != nil {
			t.Fatal(err)
		}
		if deleted {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		const writers = 12
		done := make(chan error, writers)
		start := make(chan struct{})
		for range writers {
			go func() {
				<-start
				done <- f.write(func(w io.Writer, _ string) error { _, err := io.WriteString(w, "complete"); return err })
			}()
		}
		close(start)
		won := 0
		for range writers {
			if <-done == nil {
				won++
			}
		}
		data, err := os.ReadFile(path)
		if won != 1 || err != nil || string(data) != "complete" {
			t.Errorf("deleted=%v, winners=%d, data=%q, err=%v", deleted, won, data, err)
		}
	}
}
