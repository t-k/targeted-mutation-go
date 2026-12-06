package campaign

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// M1: session-volatile environment variables must not invalidate a checkpoint,
// while variables that can influence test behavior must.
func TestReviewV099FingerprintIgnoresSessionVolatileEnv(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/fp\n\ngo 1.22\n")
	fixture(t, dir, "a.go", "package fp\n\nfunc F(x int) bool { return x > 0 }\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	env, err := environment(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, "checkpoint.jsonl")
	s := session{cfg: Config{Dir: dir, Patterns: []string{"./..."}, Checkpoint: journalPath, Jobs: 1, Timeout: 5 * time.Second, BuildTimeout: time.Minute}, env: env}

	volatile := []string{"OLDPWD", "PWD", "SHLVL", "_", "TERM_SESSION_ID", "ITERM_SESSION_ID", "SSH_AUTH_SOCK", "SSH_CONNECTION", "TMUX_PANE", "SECURITYSESSIONID", "WINDOWID", "WT_SESSION", "VSCODE_GIT_IPC_HANDLE"}
	for _, name := range volatile {
		t.Setenv(name, "first")
	}
	t.Setenv("TMT_V099_APP_MODE", "alpha")
	t.Setenv("TMT_V099_API_TOKEN", "s3cret-alpha")
	fp1, meta1, err := s.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range volatile {
		t.Setenv(name, "second")
	}
	fp2, _, err := s.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 != fp2 {
		t.Fatalf("session-volatile env change invalidated the checkpoint fingerprint")
	}
	for k, v := range meta1 {
		if strings.Contains(v, "s3cret") || strings.Contains(k, "s3cret") {
			t.Fatalf("metadata leaks raw env value: %s=%s", k, v)
		}
	}

	t.Setenv("TMT_V099_APP_MODE", "beta")
	fp3, meta3, err := s.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == fp3 {
		t.Fatalf("behavior-relevant env change did not invalidate the fingerprint")
	}
	if meta1["env:TMT_V099_APP_MODE_hash"] == "" || meta1["env:TMT_V099_APP_MODE_hash"] == meta3["env:TMT_V099_APP_MODE_hash"] {
		t.Fatalf("metadata must identify the changed variable: %q vs %q", meta1["env:TMT_V099_APP_MODE_hash"], meta3["env:TMT_V099_APP_MODE_hash"])
	}

	t.Setenv("TMT_V099_APP_MODE", "alpha")
	t.Setenv("TMT_V099_API_TOKEN", "s3cret-beta")
	fp4, meta4, err := s.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == fp4 {
		t.Fatalf("secret-like env change did not invalidate the fingerprint")
	}
	if _, ok := meta4["env:TMT_V099_API_TOKEN_hash"]; ok {
		t.Fatalf("secret-like variables must not get a per-variable hash in metadata")
	}
	if meta1["env_secret_hash"] == meta4["env_secret_hash"] {
		t.Fatalf("secret-like env change must be visible as env_secret_hash change")
	}
}

// Fingerprint metadata must name every hashed Config field that differs, e.g.
// an explicit --timeout versus the auto-derived one with the same value.
func TestReviewV099FingerprintMetadataNamesTimeoutExplicit(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/fp\n\ngo 1.22\n")
	fixture(t, dir, "a.go", "package fp\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	env, err := environment(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, "checkpoint.jsonl")
	base := Config{Dir: dir, Patterns: []string{"./..."}, Checkpoint: journalPath, Jobs: 1, Timeout: 30 * time.Second, BuildTimeout: time.Minute}
	s1 := session{cfg: base, env: env}
	explicit := base
	explicit.TimeoutExplicit = true
	s2 := session{cfg: explicit, env: env}
	fp1, m1, err := s1.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	fp2, m2, err := s2.campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if fp1 == fp2 {
		t.Skip("TimeoutExplicit no longer affects the fingerprint")
	}
	same := true
	for k, v := range m1 {
		if m2[k] != v {
			same = false
		}
	}
	if same && len(m1) == len(m2) {
		t.Fatalf("fingerprints differ but metadata is identical; mismatch error could not name the changed field")
	}
}

func TestReviewV099FingerprintEnvFilter(t *testing.T) {
	_ = os.Environ
	in := []string{"PATH=/bin", "OLDPWD=/x", "TERM_SESSION_ID=abc", "GOFLAGS=-mod=mod", "MY_PASSWORD=pw", "ITERM_SESSION_ID=w0", "KITTY_WINDOW_ID=3", "HOME=/h"}
	kept, meta := fingerprintEnv(in, false)
	joined := strings.Join(kept, "\n")
	for _, want := range []string{"PATH=/bin", "GOFLAGS=-mod=mod", "MY_PASSWORD=pw", "HOME=/h"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("fingerprint env dropped %s: %v", want, kept)
		}
	}
	for _, drop := range []string{"OLDPWD", "TERM_SESSION_ID", "ITERM_SESSION_ID", "KITTY_WINDOW_ID"} {
		if strings.Contains(joined, drop+"=") {
			t.Fatalf("fingerprint env kept volatile %s: %v", drop, kept)
		}
	}
	if _, ok := meta["env:PATH_hash"]; !ok {
		t.Fatalf("missing per-variable metadata for PATH: %v", meta)
	}
	if _, ok := meta["env:MY_PASSWORD_hash"]; ok {
		t.Fatalf("secret-like variable got per-variable metadata")
	}
	// Windows env names are case-insensitive.
	keptWin, _ := fingerprintEnv([]string{"OldPwd=/x", "Path=C:\\"}, true)
	if len(keptWin) != 1 || !strings.HasPrefix(keptWin[0], "Path=") {
		t.Fatalf("windows filter: %v", keptWin)
	}
}

// Every Config field that participates in the fingerprint hash must also be
// visible in the header metadata, so a mismatch error can name it.
func TestReviewV099FingerprintMetadataCoversEveryHashedField(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "go.mod", "module example.com/fp\n\ngo 1.22\n")
	fixture(t, dir, "a.go", "package fp\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	env, err := environment(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(dir, "checkpoint.jsonl")
	base := Config{Dir: dir, Patterns: []string{"./..."}, Checkpoint: journalPath, Jobs: 1, Timeout: 30 * time.Second, BuildTimeout: time.Minute}
	fp0, m0, err := (&session{cfg: base, env: env}).campaignFingerprint(ctx, journalPath)
	if err != nil {
		t.Fatal(err)
	}
	rt := reflect.TypeOf(base)
	for i := 0; i < rt.NumField(); i++ {
		field := rt.Field(i)
		if field.Name == "Dir" || field.Name == "Since" || field.Name == "Patterns" || field.Name == "TestPatterns" {
			continue // Dir changes the workspace; Since needs a git repository.
		}
		cfg := base
		v := reflect.ValueOf(&cfg).Elem().Field(i)
		if !mutateForFingerprint(v) {
			t.Logf("skip unsupported field %s (%s)", field.Name, field.Type)
			continue
		}
		fp, m, err := (&session{cfg: cfg, env: env}).campaignFingerprint(ctx, journalPath)
		if err != nil {
			t.Fatalf("%s: %v", field.Name, err)
		}
		if fp == fp0 {
			continue
		}
		if reflect.DeepEqual(m, m0) {
			t.Errorf("Config.%s changes the fingerprint but not the metadata", field.Name)
		}
	}
}

func mutateForFingerprint(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(!v.Bool())
	case reflect.String:
		v.SetString(v.String() + "x")
	case reflect.Int, reflect.Int64:
		v.SetInt(v.Int() + 7)
	case reflect.Float64:
		v.SetFloat(v.Float() + 0.5)
	case reflect.Slice:
		if v.Type().Elem().Kind() != reflect.String {
			return false
		}
		v.Set(reflect.Append(v, reflect.ValueOf("x").Convert(v.Type().Elem())))
	default:
		return false
	}
	return true
}
