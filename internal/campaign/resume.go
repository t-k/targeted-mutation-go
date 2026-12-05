package campaign

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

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
		return err
	}
	s.journal, err = checkpoint.OpenWithMetadata[checkpointFinding](path, fingerprint, metadata)
	return err
}

func isExcludedCheckpointPath(path string, excluded map[string]bool) bool {
	if len(excluded) == 0 {
		return false
	}
	check := func(candidate string) bool {
		if excluded[candidate] {
			return true
		}
		for excl := range excluded {
			if strings.HasPrefix(candidate, excl+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	clean := filepath.Clean(path)
	if check(clean) {
		return true
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return check(filepath.Clean(resolved))
	}
	return false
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
	env := cleanEnv()
	slices.Sort(env)
	writeHash(state, stableHash("tmt-go-checkpoint-v3", cfg, s.env, env))
	metadata := map[string]string{
		"dir":               cfg.Dir,
		"patterns":          strings.Join(cfg.Patterns, ","),
		"test_packages":     strings.Join(cfg.TestPatterns, ","),
		"lines":             strings.Join(cfg.Lines, ","),
		"test":              fmt.Sprintf("%q", cfg.TestRun),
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
		"exclude_rules":     strings.Join(cfg.ExcludeRules, ","),
		"exclude_files":     strings.Join(cfg.ExcludeFiles, ","),
		"go_version":        s.env.GOVERSION,
		"tool_version":      toolVersion(),
		"env_hash":          stableHash(env),
	}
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
	journalClean := filepath.Clean(journalPath)
	excludedFixtures := map[string]bool{journalClean: true}
	for _, raw := range s.cfg.ExcludeCheckpointPaths {
		if p := canonicalCheckpointPath(raw); p != "" {
			excludedFixtures[p] = true
		}
	}
	seen := make(map[string]bool)
	rootSeen := make(map[string]bool)
	filesState := sha256.New()
	var addFile func(string) error
	var addFixtureFile func(string) error
	var addTree func(string) error
	addFile = func(path string) error {
		clean := filepath.Clean(path)
		if seen[clean] || clean == journalClean {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		seen[clean] = true
		return hashFile(filesState, path, realWorkspace, addTree)
	}
	addFixtureFile = func(path string) error {
		if isExcludedCheckpointPath(path, excludedFixtures) {
			return nil
		}
		return addFile(path)
	}
	addTree = func(root string) error {
		canonical := filepath.Clean(root)
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			canonical = resolved
		}
		if rootSeen[canonical] {
			return nil
		}
		rootSeen[canonical] = true
		return hashTree(ctx, canonical, realWorkspace, addFixtureFile)
	}
	tool, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	toolState := sha256.New()
	if err := hashFile(toolState, tool, realWorkspace, addTree); err != nil {
		return "", nil, err
	}
	toolSum := hex.EncodeToString(toolState.Sum(nil))
	writeHash(state, toolSum)
	metadata["tool_hash"] = toolSum[:16]
	if filepath.IsAbs(s.env.GOWORK) {
		if err := addFile(s.env.GOWORK); err != nil {
			return "", nil, err
		}
	}
	if filepath.IsAbs(s.env.GOMOD) && s.env.GOMOD != os.DevNull {
		if err := addFile(s.env.GOMOD); err != nil {
			return "", nil, err
		}
	}
	if err := s.fingerprintDependencies(ctx, realWorkspace, journalClean, excludedFixtures, rootSeen, addFile); err != nil {
		return "", nil, err
	}
	filesSum := hex.EncodeToString(filesState.Sum(nil))
	writeHash(state, filesSum)
	metadata["files_hash"] = filesSum[:16]
	return hex.EncodeToString(state.Sum(nil)), metadata, nil
}

func isIgnoredCheckpointDir(path, realWorkspace string) bool {
	name := filepath.Base(path)
	if name == ".git" {
		return true
	}
	switch name {
	case ".worktree", ".worktrees", ".claude", "node_modules", "docs.local":
		if realWorkspace == "" {
			return false
		}
		parent := filepath.Clean(filepath.Dir(path))
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			parent = resolved
		}
		return parent == realWorkspace
	}
	return false
}

func hashTree(ctx context.Context, root, realWorkspace string, addFile func(string) error) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if path != root && entry.IsDir() && isIgnoredCheckpointDir(path, realWorkspace) {
			return filepath.SkipDir
		}
		if name == ".git" {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		return addFile(path)
	})
}

func hashPackageDirFixtures(ctx context.Context, pkgDir, realWorkspace string, addFile, addTree func(string) error) error {
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		full := filepath.Join(pkgDir, name)
		if isIgnoredCheckpointDir(full, realWorkspace) {
			continue
		}
		if entry.IsDir() {
			if name == "testdata" {
				if err := addTree(full); err != nil {
					return err
				}
				continue
			}
			// Walk non-Go-package fixture subdirectories (e.g. fixtures/) while skipping
			// unrelated nested Go packages and ignored trees.
			if err := hashFixtureSubdir(ctx, full, realWorkspace, addFile, addTree); err != nil {
				return err
			}
			continue
		}
		if err := addFile(full); err != nil {
			return err
		}
	}
	return nil
}

func hashFixtureSubdir(ctx context.Context, dir, realWorkspace string, addFile, addTree func(string) error) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".go") {
			// Separate Go package directory; only hashed if listed by go list -deps -test.
			return nil
		}
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		full := filepath.Join(dir, name)
		if isIgnoredCheckpointDir(full, realWorkspace) {
			continue
		}
		if entry.IsDir() {
			if name == "testdata" {
				if err := addTree(full); err != nil {
					return err
				}
				continue
			}
			if err := hashFixtureSubdir(ctx, full, realWorkspace, addFile, addTree); err != nil {
				return err
			}
			continue
		}
		if err := addFile(full); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) fingerprintDependencies(ctx context.Context, realWorkspace, journalClean string, excludedFixtures, rootSeen map[string]bool, addFile func(string) error) error {
	args := append([]string{"list", "-deps", "-test", "-json"}, s.buildFlags()...)
	args = append(args, append(slices.Clone(s.cfg.Patterns), s.testPatterns()...)...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Env, cmd.Dir = cleanEnv(), s.cfg.Dir
	outcome := configureProcessGrace(cmd, s.killGrace())
	out, err := outputWithCleanup(ctx, cmd, 0, outcome)
	if err != nil {
		return fmt.Errorf("go list dependency files: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(out))
	var files, localPkgDirs []string
	for {
		var pkg struct {
			Dir                                                                  string
			GoFiles, CgoFiles, TestGoFiles, XTestGoFiles                         []string
			CFiles, CXXFiles, MFiles, HFiles, FFiles, SFiles, SwigFiles          []string
			SwigCXXFiles, SysoFiles, EmbedFiles, TestEmbedFiles, XTestEmbedFiles []string
			Module                                                               *struct {
				GoMod, Dir string
				Main       bool
				Replace    *struct{ Dir, Version string }
			}
		}
		if err := decoder.Decode(&pkg); err != nil {
			if err != io.EOF {
				return err
			}
			break
		}
		if module := pkg.Module; module != nil {
			if module.GoMod != "" {
				files = append(files, module.GoMod)
			}
			if (module.Main || (module.Replace != nil && module.Replace.Dir != "" && module.Replace.Version == "")) && pkg.Dir != "" {
				localPkgDirs = append(localPkgDirs, pkg.Dir)
			}
		}
		for _, file := range slices.Concat(pkg.GoFiles, pkg.CgoFiles, pkg.TestGoFiles, pkg.XTestGoFiles,
			pkg.CFiles, pkg.CXXFiles, pkg.MFiles, pkg.HFiles, pkg.FFiles, pkg.SFiles, pkg.SwigFiles,
			pkg.SwigCXXFiles, pkg.SysoFiles, pkg.EmbedFiles, pkg.TestEmbedFiles, pkg.XTestEmbedFiles) {
			if !filepath.IsAbs(file) {
				file = filepath.Join(pkg.Dir, file)
			}
			files = append(files, filepath.Clean(file))
		}
	}
	var collected []string
	collectFile := func(path string) error {
		clean := filepath.Clean(path)
		if clean == journalClean {
			return nil
		}
		collected = append(collected, clean)
		return nil
	}
	collectFixtureFile := func(path string) error {
		if isExcludedCheckpointPath(path, excludedFixtures) {
			return nil
		}
		return collectFile(path)
	}
	collectTree := func(root string) error {
		canonical := filepath.Clean(root)
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			canonical = resolved
		}
		if rootSeen[canonical] {
			return nil
		}
		rootSeen[canonical] = true
		return hashTree(ctx, canonical, realWorkspace, collectFixtureFile)
	}
	slices.Sort(localPkgDirs)
	for _, dir := range slices.Compact(localPkgDirs) {
		if err := hashPackageDirFixtures(ctx, dir, realWorkspace, collectFixtureFile, collectTree); err != nil {
			return err
		}
	}
	collected = append(collected, files...)
	slices.Sort(collected)
	for _, path := range slices.Compact(collected) {
		if err := addFile(path); err != nil {
			return err
		}
	}
	return nil
}

func hashFile(state hash.Hash, path, realWorkspace string, addTree func(string) error) error {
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
		if info.IsDir() {
			if realDir, evalErr := filepath.EvalSymlinks(path); evalErr == nil {
				if isStrictAncestorDir(realDir, realWorkspace) {
					return fmt.Errorf("directory symlink escapes above workspace: %s", path)
				}
				return addTree(realDir)
			}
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
	writeHash(state, info.Mode().String())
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
	return stableHash(f.ID, s.baselineKey, trace)
}

func (s *session) hasCachedEdit(f Finding, site *target.Site, reached []*consumer) bool {
	if s.journal == nil {
		return false
	}
	key := s.cachedEditKey(f, site, reached)
	saved, ok := s.journal.Get(key)
	return ok && saved.ID == f.ID && checkpointVerdict(saved.Status) && saved.Detail != "killed by timeout"
}

func (s *session) cachedEdit(f Finding, site *target.Site, reached []*consumer, run func() sourceResult) sourceResult {
	if s.journal == nil {
		return run()
	}
	key := s.cachedEditKey(f, site, reached)
	if saved, ok := s.journal.Get(key); ok && saved.ID == f.ID && checkpointVerdict(saved.Status) && saved.Detail != "killed by timeout" {
		if err := s.journal.Touch(key); err != nil {
			return sourceResult{jobResult: jobResult{err: err}}
		}
		restored := saved.Finding
		restored.LegacyID = f.LegacyID
		restored.IdentityFile = f.IdentityFile
		restored.RuleCategory = f.RuleCategory
		restored.StartLine = f.StartLine
		if restored.EndLine == 0 {
			restored.EndLine = f.EndLine
		}
		return sourceResult{jobResult: jobResult{finding: restored}, resumed: true}
	}
	result := run()
	if result.err == nil && checkpointVerdict(result.finding.Status) && !result.signalKilled && !result.timedOutKilled && result.finding.Detail != "killed by timeout" {
		s.annotateFindingLikelyEquivalent(&result.finding)
		result.err = s.journal.Put(key, checkpointFinding{
			Finding:              result.finding,
			ProvisionalUnchanged: s.isProvisionalUnchanged(result.finding),
		})
	}
	return result
}

func checkpointVerdict(status string) bool {
	switch status {
	case "killed", "non-viable", "input-gap", "assertion-gap", "source-survivor", "untested-change":
		return true
	}
	return false
}
