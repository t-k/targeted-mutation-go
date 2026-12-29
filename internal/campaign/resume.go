package campaign

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/t-k/targeted-mutation-go/internal/analysis"
	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
	"github.com/t-k/targeted-mutation-go/internal/target"
)

func (s *session) openCheckpoint(ctx context.Context) error {
	path, err := filepath.Abs(s.cfg.Checkpoint)
	if err != nil {
		return err
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(parent, filepath.Base(path))
	}
	fingerprint, metadata, err := s.campaignFingerprint(ctx, path)
	if err != nil {
		return fmt.Errorf("compute checkpoint fingerprint: %w", err)
	}
	if s.cfg.CheckpointReset {
		var reset bool
		s.journal, reset, err = checkpoint.OpenOrResetWithMetadata[checkpointFinding](path, fingerprint, metadata)
		if reset && s.cfg.Warn != nil {
			fmt.Fprintf(s.cfg.Warn, "warning: checkpoint fingerprint mismatch for %s; resetting checkpoint\n", path)
		}
		s.warnTornCheckpointTail(path)
		return err
	}
	s.journal, err = checkpoint.OpenWithMetadata[checkpointFinding](path, fingerprint, metadata)
	s.warnTornCheckpointTail(path)
	return err
}

// isExcludedCheckpointPath also resolves path, so a symlink to an excluded file
// is excluded as well.
func isExcludedCheckpointPath(path string, excluded map[string]bool) bool {
	clean := filepath.Clean(path)
	if underAny(excluded, clean) {
		return true
	}
	resolved, err := filepath.EvalSymlinks(clean)
	return err == nil && underAny(excluded, filepath.Clean(resolved))
}

func canonicalCheckpointPath(raw string) string {
	if raw == "" {
		return ""
	}
	path, err := filepath.Abs(raw)
	if err != nil {
		return ""
	}
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	var suffix []string
	cur := path
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved)
		}
	}
	return path
}

// sessionVolatileEnv lists variables that identify a terminal, login or
// multiplexer session rather than anything a test can meaningfully depend on.
// They change on every new tab, SSH login or reboot, so hashing them would make
// crash recovery with --checkpoint impossible (the exact case it exists for).
var sessionVolatileEnv = map[string]bool{
	"_": true, "OLDPWD": true, "PWD": true, "SHLVL": true,
	"TERM_SESSION_ID": true, "ITERM_SESSION_ID": true, "ITERM_PROFILE": true, "SECURITYSESSIONID": true,
	"TERM_PROGRAM_VERSION": true, "LaunchInstanceID": true, "__CFBundleIdentifier": true, "XPC_SERVICE_NAME": true, "XPC_FLAGS": true,
	"SSH_AUTH_SOCK": true, "SSH_AGENT_PID": true, "SSH_CLIENT": true, "SSH_CONNECTION": true, "SSH_TTY": true, "GPG_TTY": true,
	"TMUX": true, "TMUX_PANE": true, "STY": true, "WINDOW": true, "WINDOWID": true,
	"KITTY_WINDOW_ID": true, "KITTY_PID": true, "KITTY_LISTEN_ON": true, "WEZTERM_PANE": true, "WEZTERM_UNIX_SOCKET": true,
	"ALACRITTY_WINDOW_ID": true, "ALACRITTY_SOCKET": true, "WT_SESSION": true, "WT_PROFILE_ID": true,
	"XDG_SESSION_ID": true, "XDG_SESSION_COOKIE": true, "DBUS_SESSION_BUS_ADDRESS": true,
	"SESSIONNAME": true, "CLIENTNAME": true,
}

// sessionVolatileEnvPrefixes covers editor terminal integrations that export
// per-window IPC handles.
var sessionVolatileEnvPrefixes = []string{"VSCODE_GIT_", "VSCODE_IPC_", "VSCODE_INJECTION", "VSCODE_NONCE", "VSCODE_PID", "VSCODE_CWD", "TERMINAL_EMULATOR_"}

// diagnosableEnv reports whether a variable is a well-known, non-sensitive
// build or runtime input whose own hash may be written to the journal header
// so a mismatch error can name it. Every other variable still invalidates the
// fingerprint but is only reported through the aggregate env_other_hash: an
// unsalted per-variable digest of an arbitrary value (a DATABASE_URL, a PIN)
// could be guessed offline from a copied checkpoint.
func diagnosableEnv(upper string) bool {
	// An explicit list, not a GO*/LC_* prefix: application variables such as
	// GO_SERVICE_PIN or GOOGLE_API_KEY share those prefixes. GOPROXY, GOAUTH
	// and friends can embed credentials and stay aggregate-only.
	switch upper {
	case "GOFLAGS", "GOOS", "GOARCH", "GOPATH", "GOROOT", "GOCACHE", "GOMODCACHE", "GOTOOLCHAIN", "GOEXPERIMENT",
		"GODEBUG", "GOWORK", "GO111MODULE", "GOAMD64", "GOARM", "GOARM64", "GO386", "GOMIPS", "GOMIPS64", "GOPPC64",
		"GORISCV64", "GOWASM", "GOMAXPROCS", "GOGC", "GOMEMLIMIT", "GOTRACEBACK", "GOTMPDIR", "GOBIN", "GOENV",
		"GOCOVERDIR", "GOFIPS140", "GOTELEMETRY", "GOSUMDB", "GOVCS", "GOEXE",
		"CGO_ENABLED", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS",
		"LC_ALL", "LC_COLLATE", "LC_CTYPE", "LC_MESSAGES", "LC_MONETARY", "LC_NUMERIC", "LC_TIME":
		return true
	}
	switch upper {
	case "PATH", "HOME", "TMPDIR", "TMP", "TEMP", "TZ", "LANG", "LANGUAGE", "SHELL", "USER", "LOGNAME",
		"CC", "CXX", "AR", "PKG_CONFIG", "PKG_CONFIG_PATH", "CFLAGS", "CXXFLAGS", "LDFLAGS",
		"TERM", "COLUMNS", "LINES", "NO_COLOR", "CI", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
		"RAPID_NOFAILFILE", "SYSTEMROOT", "COMSPEC", "PATHEXT":
		return true
	}
	return false
}

// fingerprintEnv drops session-volatile variables from env and returns the
// sorted remainder (to be hashed) plus header metadata that lets a mismatch
// error name a changed well-known variable without recording raw values.
func fingerprintEnv(env []string, caseInsensitive bool) ([]string, map[string]string) {
	volatile := make(map[string]bool, len(sessionVolatileEnv))
	for name := range sessionVolatileEnv {
		volatile[envKeyLookup(name, caseInsensitive)] = true
	}
	kept := make([]string, 0, len(env))
	metadata := make(map[string]string)
	var others []string
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		lookup := envKeyLookup(name, caseInsensitive)
		if name == "" || volatile[lookup] {
			continue
		}
		upper := strings.ToUpper(name)
		skip := false
		for _, prefix := range sessionVolatileEnvPrefixes {
			if strings.HasPrefix(upper, prefix) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		kept = append(kept, entry)
		key := "env:" + name + "_hash"
		if !diagnosableEnv(upper) || !validMetadataKey(key) {
			others = append(others, entry)
			continue
		}
		metadata[key] = stableHash(entry)[:16]
	}
	slices.Sort(kept)
	slices.Sort(others)
	metadata["env_other_hash"] = stableHash(others)[:16]
	return kept, metadata
}

func validMetadataKey(key string) bool {
	return len(key) <= 256 && utf8.ValidString(key) && !strings.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

const checkpointFingerprintVersion = "tmt-go-checkpoint-v7"

func (s *session) campaignFingerprint(ctx context.Context, journalPath string) (string, map[string]string, error) {
	state := sha256.New()
	cfg := s.cfg
	cfg.Checkpoint = ""
	cfg.CheckpointReset = false
	cfg.ReportOnly = false
	cfg.BaselineTimeout = 0
	cfg.BaselineTimeoutExplicit = false
	cfg.KillGrace = 0
	cfg.KillGraceExplicit = false
	cfg.AfterAbnormalExit = ""
	cfg.Verbose = false
	cfg.Quiet = false
	cfg.InfraRetries = 0
	cfg.Jobs = 0
	cfg.KilledFindings = false
	cfg.ShowUnreached = false
	cfg.WitnessPackage = ""
	cfg.VerifyWitnesses = false
	cfg.SuggestAssertions = false
	cfg.Audit = 0
	cfg.RequireTests = false
	cfg.RequireReached = false
	cfg.ExcludeCheckpointPaths = nil
	cfg.CheckpointInclude = normalizeCheckpointIncludes(cfg.Dir, cfg.CheckpointInclude)
	cfg.CheckpointExclude = normalizeCheckpointExcludes(cfg.CheckpointExclude)
	env, envMetadata := fingerprintEnv(cleanEnv(), runtime.GOOS == "windows")
	writeHash(state, stableHash(checkpointFingerprintVersion, cfg, s.env, env))
	metadata := map[string]string{
		"dir":               cfg.Dir,
		"patterns":          strings.Join(cfg.Patterns, ","),
		"test_packages":     strings.Join(cfg.TestPatterns, ","),
		"lines":             strings.Join(cfg.Lines, ","),
		"test":              fmt.Sprintf("%q", cfg.TestRun),
		"skip_test":         fmt.Sprintf("%q", cfg.SkipTest),
		"since":             fmt.Sprintf("%q", cfg.Since),
		"comparison":        cfg.Comparison,
		"tags":              fmt.Sprintf("%q", cfg.Tags),
		"timeout":           cfg.Timeout.String(),
		"timeout_recheck":   cfg.TimeoutRecheck,
		"build_timeout":     cfg.BuildTimeout.String(),
		"network":           cfg.Network,
		"full":              fmt.Sprintf("%t", cfg.Full),
		"source_only":       fmt.Sprintf("%t", cfg.SourceOnly),
		"include_generated": fmt.Sprintf("%t", cfg.IncludeGenerated),
		"conventional":      fmt.Sprintf("%t", cfg.Conventional),
		"verify_survivors":  fmt.Sprintf("%t", cfg.VerifySurvivors),
		"undo_changes":      fmt.Sprintf("%t", cfg.UndoChanges),
		"no_weakened_tests": fmt.Sprintf("%t", cfg.NoWeakenedTests),
		"shard":             fmt.Sprintf("%q", cfg.Shard),
		"rules":             strings.Join(cfg.Rules, ","),
		"exclude_rules":     strings.Join(cfg.ExcludeRules, ","),
		"exclude_files":     strings.Join(cfg.ExcludeFiles, ","),
		"go_version":        s.env.GOVERSION,
		"tool_version":      toolVersion(),
		"env_hash":          stableHash(env),
		"timeout_explicit":  fmt.Sprintf("%t", cfg.TimeoutExplicit),
		"list":              fmt.Sprintf("%t", cfg.List),

		"fingerprint_version":     checkpointFingerprintVersion,
		"checkpoint_include_hash": stableHash(cfg.CheckpointInclude)[:16],
		"checkpoint_exclude_hash": stableHash(cfg.CheckpointExclude)[:16],
	}
	maps.Copy(metadata, envMetadata)
	if cfg.Since != "" {
		revision, err := git(ctx, cfg.Dir, "rev-parse", "--verify", "--end-of-options", cfg.Since+"^{commit}")
		if err != nil {
			return "", nil, err
		}
		rev := strings.TrimSpace(string(revision))
		writeHash(state, string(revision))
		metadata["since_commit"] = rev
	}
	workspace := cfg.Dir
	if filepath.IsAbs(s.env.GOWORK) {
		workspace = filepath.Dir(s.env.GOWORK)
	} else if filepath.IsAbs(s.env.GOMOD) && s.env.GOMOD != os.DevNull {
		workspace = filepath.Dir(s.env.GOMOD)
	}
	realWorkspace := workspace
	if resolved, err := filepath.EvalSymlinks(workspace); err == nil {
		realWorkspace = resolved
	}
	tool, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	toolState := sha256.New()
	if err := hashFile(toolState, tool); err != nil {
		return "", nil, err
	}
	toolSum := hex.EncodeToString(toolState.Sum(nil))
	writeHash(state, toolSum)
	metadata["tool_hash"] = toolSum[:16]
	filesSum, fileDigests, err := s.fingerprintInputs(ctx, filepath.Clean(journalPath), realWorkspace, cfg.CheckpointInclude)
	if err != nil {
		return "", nil, err
	}
	writeHash(state, filesSum)
	metadata["files_hash"] = filesSum[:16]
	metadata[checkpoint.FileDigestsKey] = fileDigests
	return hex.EncodeToString(state.Sum(nil)), metadata, nil
}

// fingerprintInputs hashes every file whose change can alter a verdict: the
// dependency inputs go list names, the other files of the local modules, and
// the --checkpoint-include paths. It also returns short digests of the project's
// own files, which only serve to name the changed ones in an error.
func (s *session) fingerprintInputs(ctx context.Context, journal, realWorkspace string, includes []string) (string, string, error) {
	listed, err := s.dependencyInputs(ctx)
	if err != nil {
		return "", "", err
	}
	required := listed.required
	for _, path := range []string{s.env.GOWORK, s.env.GOMOD} {
		if filepath.IsAbs(path) && path != os.DevNull {
			required = append(required, filepath.Clean(path))
		}
	}
	roots, err := s.localModuleRoots(ctx, listed.roots, realWorkspace)
	if err != nil {
		return "", "", err
	}
	collector := s.newFixtureCollector(journal, realWorkspace, roots, listed.packageDirs)
	for _, root := range roots {
		if err := collector.collectModule(ctx, root); err != nil {
			return "", "", err
		}
	}
	for _, path := range listed.ignored {
		if !underAny(collector.outputs, path) && !collector.isExcluded(path) {
			collector.addFile(path, false)
		}
	}
	for _, path := range includes {
		if err := collector.collectInclude(ctx, path); err != nil {
			return "", "", err
		}
	}
	state := sha256.New()
	digests, err := collector.writeTo(ctx, state, required)
	if err != nil {
		return "", "", err
	}
	collector.warn(s.cfg.Warn)
	return hex.EncodeToString(state.Sum(nil)), digests, nil
}

func hashFile(state hash.Hash, path string) error {
	linfo, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return err
		}
		writeHash(state, "symlink")
		writeHash(state, path)
		writeHash(state, target)
		info, err := os.Stat(path)
		if err != nil {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return hashRegularFile(state, path)
	}
	if !linfo.Mode().IsRegular() {
		writeHash(state, "special")
		writeHash(state, path)
		writeHash(state, linfo.Mode().String())
		return nil
	}
	return hashRegularFile(state, path)
}

func isStrictAncestorDir(ancestor, child string) bool {
	if ancestor == "" || child == "" {
		return false
	}
	rel, err := filepath.Rel(ancestor, child)
	if err != nil {
		return false
	}
	clean := filepath.Clean(rel)
	return filepath.IsLocal(clean) && clean != "."
}

func hashRegularFile(state hash.Hash, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		writeHash(state, "special")
		writeHash(state, path)
		writeHash(state, info.Mode().String())
		return nil
	}
	contents := sha256.New()
	if _, err := io.Copy(contents, file); err != nil {
		return err
	}
	writeHash(state, path)
	// The other permission bits follow the umask of whoever wrote the file and
	// do not change what a test reads or runs.
	writeHash(state, strconv.FormatBool(info.Mode().Perm()&0o111 != 0))
	writeHash(state, string(contents.Sum(nil)))
	return nil
}

func writeHash(state hash.Hash, field string) { fmt.Fprintf(state, "%d:%s", len(field), field) }

func canonicalBaselineKey(packages map[string]string, inventory map[string][]string) string {
	var sorted map[string][]string
	if inventory != nil {
		sorted = make(map[string][]string, len(inventory))
		for pkg, events := range inventory {
			cloned := slices.Clone(events)
			slices.Sort(cloned)
			sorted[pkg] = cloned
		}
	}
	return stableHash(packages, sorted)
}

func stableHash(values ...any) string {
	data, err := json.Marshal(values)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *session) cachedEditKey(f Finding, site *target.Site, reached []*consumer) string {
	type observation struct {
		Package string
		Summary analysis.Summary
	}
	var trace []observation
	if site != nil {
		for _, bin := range reached {
			trace = append(trace, observation{Package: bin.pkg, Summary: bin.seen[site.ID]})
		}
		slices.SortFunc(trace, func(a, b observation) int { return strings.Compare(a.Package, b.Package) })
	}
	return editGroup(f) + ":" + stableHash(f.ID, s.baselineKey, trace)
}

func editGroup(f Finding) string { return "edit:" + f.ID }

func (s *session) requiresIndividual(f Finding) bool {
	_, rejected := s.auditCorrections[f.ID]
	return rejected || s.journal != nil && s.journal.Invalidated(editGroup(f))
}

// verdictKey separates the verdicts of runs that may confirm a timeout with the limit of
// single tests from those that always use the limit of the package, because they can
// differ. The number of workers itself makes no difference.
func (s *session) verdictKey(baseline string) string {
	if s.shortensLimits() {
		return baseline + ":test-limits"
	}
	return baseline
}

// provisionalKillKey stores a kill seen while other workers were running. The
// journal never replaces a record, so the verdict gets its regular key only
// after settle, and an interrupted run leaves the kill to be confirmed by
// the run that resumes it.
func provisionalKillKey(key string) string { return key + ":parallel-kill" }

// lookupCachedEdit returns the reusable record for key and the key it is stored
// under. A run without other workers has no recheck phase that could confirm a
// provisional kill, so it evaluates the candidate again instead.
func (s *session) lookupCachedEdit(f Finding, key string) (checkpointFinding, string, bool) {
	keys := []string{key}
	if s.cfg.Jobs > 1 {
		keys = append(keys, provisionalKillKey(key))
	}
	for _, candidate := range keys {
		saved, ok := s.journal.Get(candidate)
		if ok && saved.ID == f.ID && checkpointVerdict(saved.Status) {
			return saved, candidate, true
		}
	}
	return checkpointFinding{}, "", false
}

func (s *session) hasCachedEdit(f Finding, site *target.Site, reached []*consumer) bool {
	if s.journal == nil {
		return false
	}
	_, _, ok := s.lookupCachedEdit(f, s.cachedEditKey(f, site, reached))
	return ok
}

func (s *session) cachedEdit(f Finding, site *target.Site, reached []*consumer, run func() sourceResult) sourceResult {
	if s.journal == nil {
		return run()
	}
	key := s.cachedEditKey(f, site, reached)
	if saved, savedKey, ok := s.lookupCachedEdit(f, key); ok {
		if err := s.journal.Touch(savedKey); err != nil {
			return sourceResult{jobResult: jobResult{err: err}}
		}
		restored := saved.Finding
		restored.LegacyID = f.LegacyID
		restored.IdentityFile = f.IdentityFile
		restored.RuleCategory = f.RuleCategory
		restored.Observed = f.Observed
		restored.StartLine = f.StartLine
		if restored.EndLine == 0 {
			restored.EndLine = f.EndLine
		}
		// The record does not tell which of several tests crashed.
		unattributed := saved.Unattributed || strings.HasPrefix(restored.Detail, crashKillDetail) && len(topLevelTests(restored.Tests)) > 1
		return sourceResult{jobResult: jobResult{finding: restored, failedPkg: saved.FailedPkg, leaked: saved.Leaked, unattributed: unattributed, focus: saved.Focus.run()}, batched: saved.Batched, resumed: true, provisional: saved.ParallelKill, timedOutKilled: isTimeoutKill(restored)}
	}
	result := run()
	if cacheableResult(result.jobResult, result.timedOutKilled) {
		s.annotateFindingLikelyEquivalent(&result.finding)
		entry := s.cachedSnapshot(result.finding)
		entry.Batched = result.batched
		if s.cfg.Jobs > 1 && result.finding.Status == "killed" {
			result.provisional, entry.ParallelKill = true, true
			entry.FailedPkg = result.failedPkg
			entry.Unattributed, entry.Leaked = result.unattributed, result.leaked
			key = provisionalKillKey(key)
		}
		result.err = s.journal.Put(key, entry)
	}
	return result
}

// cacheableResult reports whether a verdict may be persisted for reuse by a
// resumed campaign, on every path that stores results. A kill caused by an
// external signal (OOM killer, a parent sending SIGKILL) depends on the
// environment and must be evaluated again. So must a timeout, unless a run
// without other workers exceeded the deadline as well: timedOutKilled is set
// only by that confirmation. --timeout and --timeout-recheck are part of the
// fingerprint, so a confirmed timeout is never reused under other limits.
func cacheableResult(result jobResult, timedOutKilled bool) bool {
	if isTimeoutKill(result.finding) && !timedOutKilled {
		return false
	}
	return result.err == nil && checkpointVerdict(result.finding.Status) && !result.signalKilled
}

const (
	timeoutKillDetail = "killed by timeout"
	hangingDetail     = " (hanging: " // follows timeoutKillDetail
	crashKillDetail   = "killed by crash"
)

func isTimeoutKill(f Finding) bool {
	return f.Status == "killed" && (f.Detail == timeoutKillDetail || strings.HasPrefix(f.Detail, timeoutKillDetail+hangingDetail))
}

func (s *session) warnTornCheckpointTail(path string) {
	if s.journal != nil && s.cfg.Warn != nil && s.journal.RecoveredTornTail() {
		fmt.Fprintf(s.cfg.Warn, "warning: discarded a malformed final record in checkpoint %s (likely an interrupted write); that candidate will be re-evaluated\n", path)
	}
}

func checkpointVerdict(status string) bool {
	switch status {
	case "killed", "non-viable", "input-gap", "assertion-gap", "source-survivor", "untested-change":
		return true
	}
	return false
}
