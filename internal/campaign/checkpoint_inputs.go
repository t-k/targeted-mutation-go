package campaign

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/checkpoint"
)

// ValidateCheckpointInputs checks --checkpoint-include and --checkpoint-exclude
// values that can be judged without loading any package. Relative include paths
// resolve against dir. Includes that would swallow a whole module or workspace
// are rejected later, once the module roots are known.
func ValidateCheckpointInputs(dir string, include, exclude []string) error {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	for _, raw := range include {
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("invalid --checkpoint-include %q: path must not be empty", raw)
		}
		if _, err := os.Stat(checkpointIncludePath(dir, raw)); err != nil {
			return fmt.Errorf("invalid --checkpoint-include %q: %w", raw, err)
		}
	}
	return validateGlobPatterns("--checkpoint-exclude", dir, exclude)
}

func checkpointIncludePath(dir, raw string) string {
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(dir, raw)
	}
	return filepath.Clean(raw)
}

func sortedUnique(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := slices.Clone(values)
	slices.Sort(out)
	return slices.Compact(out)
}

// normalizeCheckpointIncludes returns sorted absolute include paths, so order,
// repetition and spelling differences do not change the fingerprint.
func normalizeCheckpointIncludes(dir string, include []string) []string {
	paths := make([]string, 0, len(include))
	for _, raw := range include {
		paths = append(paths, checkpointIncludePath(dir, raw))
	}
	return sortedUnique(paths)
}

// normalizeCheckpointExcludes returns sorted patterns in one spelling per
// meaning. "./x" stays distinct from "x": the former matches one path and the
// latter matches that basename in every directory.
func normalizeCheckpointExcludes(exclude []string) []string {
	patterns := make([]string, 0, len(exclude))
	for _, raw := range exclude {
		slashed := filepath.ToSlash(raw)
		trimmed := strings.TrimRight(slashed, "/")
		if trimmed == "" {
			trimmed = slashed
		}
		pattern := normalizeGlobPath(trimmed)
		if strings.Contains(trimmed, "/") && !strings.Contains(pattern, "/") {
			pattern = "./" + pattern
		}
		patterns = append(patterns, pattern)
	}
	return sortedUnique(patterns)
}

// dependencyInputs is what go list reports about the campaign's packages.
type dependencyInputs struct {
	// required files are compiled or embedded; no option can exclude them.
	required []string
	// ignored files sit in a local package directory but are left out by build
	// constraints. Tests can still read them, so they count as fixtures.
	ignored []string
	// roots are the directories of main and locally replaced modules.
	roots []string
	// packageDirs are the directories of packages in those modules.
	packageDirs []string
}

func (s *session) dependencyInputs(ctx context.Context) (dependencyInputs, error) {
	var inputs dependencyInputs
	args := append([]string{"list", "-deps", "-test", "-json"}, s.buildFlags()...)
	args = append(args, append(slices.Clone(s.cfg.Patterns), s.testPatterns()...)...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Env, cmd.Dir = cleanEnv(), s.cfg.Dir
	outcome := configureProcessGrace(cmd, s.killGrace())
	out, err := outputWithCleanup(ctx, cmd, 0, outcome)
	if err != nil {
		return inputs, fmt.Errorf("go list dependency files: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg struct {
			Dir                                                                  string
			GoFiles, CgoFiles, TestGoFiles, XTestGoFiles                         []string
			CFiles, CXXFiles, MFiles, HFiles, FFiles, SFiles, SwigFiles          []string
			SwigCXXFiles, SysoFiles, EmbedFiles, TestEmbedFiles, XTestEmbedFiles []string
			IgnoredGoFiles, IgnoredOtherFiles                                    []string
			Module                                                               *struct {
				GoMod, Dir string
				Main       bool
				Replace    *struct{ Dir, Version string }
			}
		}
		if err := decoder.Decode(&pkg); err != nil {
			if errors.Is(err, io.EOF) {
				return inputs, nil
			}
			return inputs, fmt.Errorf("decode go list dependency files: %w", err)
		}
		absolute := func(groups ...[]string) []string {
			files := slices.Concat(groups...)
			for i, file := range files {
				if !filepath.IsAbs(file) {
					file = filepath.Join(pkg.Dir, file)
				}
				files[i] = filepath.Clean(file)
			}
			return files
		}
		inputs.required = append(inputs.required, absolute(pkg.GoFiles, pkg.CgoFiles, pkg.TestGoFiles, pkg.XTestGoFiles,
			pkg.CFiles, pkg.CXXFiles, pkg.MFiles, pkg.HFiles, pkg.FFiles, pkg.SFiles, pkg.SwigFiles,
			pkg.SwigCXXFiles, pkg.SysoFiles, pkg.EmbedFiles, pkg.TestEmbedFiles, pkg.XTestEmbedFiles)...)
		module := pkg.Module
		if module == nil {
			continue
		}
		if module.GoMod != "" {
			inputs.required = append(inputs.required, filepath.Clean(module.GoMod))
		}
		replaced := module.Replace != nil && module.Replace.Dir != "" && module.Replace.Version == ""
		if !module.Main && !replaced {
			continue
		}
		if replaced {
			inputs.roots = append(inputs.roots, module.Replace.Dir)
		} else if module.Dir != "" {
			inputs.roots = append(inputs.roots, module.Dir)
		}
		if pkg.Dir != "" {
			inputs.packageDirs = append(inputs.packageDirs, pkg.Dir)
			inputs.ignored = append(inputs.ignored, absolute(pkg.IgnoredGoFiles, pkg.IgnoredOtherFiles)...)
		}
	}
}

// localModuleRoots returns the canonical directories of every main module
// (including go.work members no selected package belongs to) and every locally
// replaced module in the dependency graph.
func (s *session) localModuleRoots(ctx context.Context, listed []string, realWorkspace string) ([]string, error) {
	mainDirs, err := listModuleDirs(ctx, s.cfg.Dir)
	if err != nil {
		if ctx.Err() != nil || (filepath.IsAbs(s.env.GOMOD) && s.env.GOMOD != os.DevNull) || filepath.IsAbs(s.env.GOWORK) {
			return nil, err
		}
		// GOPATH mode has no modules; the project directory is the only root.
		mainDirs = []string{realWorkspace}
	}
	var roots []string
	for _, dir := range append(mainDirs, listed...) {
		roots = append(roots, canonicalScopePath(dir))
	}
	return sortedUnique(roots), nil
}

// walkMode is how a directory is scanned. The same directory can be reached in
// several modes (a testdata symlink into a package, for example), and one scan
// must not hide what another would have found.
type walkMode struct {
	// full also collects .go files.
	full bool
	// testdata keeps directories that are skipped as tool state elsewhere.
	testdata bool
	// explicit marks a --checkpoint-include tree: --checkpoint-exclude does
	// not apply and unreadable paths are errors.
	explicit bool
}

type walkVisit struct {
	dir  string
	mode walkMode
}

// fixtureCollector gathers the files whose changes invalidate a checkpoint
// although no package lists them. Collected paths are hashed in sorted order.
type fixtureCollector struct {
	dir       string
	workspace string
	roots     []string
	journal   string
	// outputs are files this tool writes itself, plus its configuration.
	outputs map[string]bool
	// caches are Go cache and temporary directories, which change on every run.
	caches  []string
	exclude []string

	visited map[walkVisit]bool
	// files maps a path to whether failing to read it is an error.
	files map[string]bool
	// notes maps a path to a description hashed instead of (or, for symlinks,
	// in addition to) its contents.
	notes      map[string][]string
	unreadable []string
	escaping   []string
}

func (s *session) newFixtureCollector(journal, realWorkspace string, roots, packageDirs []string) *fixtureCollector {
	c := &fixtureCollector{
		dir: canonicalScopePath(s.cfg.Dir), workspace: realWorkspace, roots: roots, journal: journal,
		outputs: map[string]bool{journal: true},
		exclude: normalizeCheckpointExcludes(s.cfg.CheckpointExclude),
		visited: make(map[walkVisit]bool),
		files:   make(map[string]bool),
		notes:   make(map[string][]string),
	}
	for _, raw := range s.cfg.ExcludeCheckpointPaths {
		if path := canonicalCheckpointPath(raw); path != "" {
			c.outputs[path] = true
		}
	}
	// A cache directory that holds the project (tests often run below TMPDIR)
	// must stay visible, or the project's own fixtures would be skipped.
	var protected []string
	for _, dir := range slices.Concat([]string{s.cfg.Dir, realWorkspace}, roots, packageDirs) {
		protected = append(protected, canonicalScopePath(dir))
	}
	for _, raw := range []string{s.env.GOCACHE, s.env.GOMODCACHE, s.env.GOTMPDIR, os.TempDir(), s.scratch} {
		if !filepath.IsAbs(raw) {
			continue
		}
		cache := canonicalScopePath(raw)
		if !slices.ContainsFunc(protected, func(dir string) bool { return dir == cache || isStrictAncestorDir(cache, dir) }) {
			c.caches = append(c.caches, cache)
		}
	}
	return c
}

// collectModule scans one local module root for fixtures.
func (c *fixtureCollector) collectModule(ctx context.Context, root string) error {
	return c.walk(ctx, root, walkMode{})
}

// collectInclude adds one --checkpoint-include path.
func (c *fixtureCollector) collectInclude(ctx context.Context, path string) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("--checkpoint-include %q: %w", path, err)
	}
	if c.aboveProject(real) {
		return fmt.Errorf("--checkpoint-include %q contains a whole module or workspace root; name the files or directories the tests read", path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("--checkpoint-include %q: %w", path, err)
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		path = real // Only a parent directory was a link; use one spelling.
	}
	if err := c.addEntry(ctx, path, info.Mode().Type(), walkMode{full: true, explicit: true}); err != nil {
		return fmt.Errorf("--checkpoint-include %q: %w", path, err)
	}
	return nil
}

// aboveProject reports whether dir strictly contains the workspace or a module.
func (c *fixtureCollector) aboveProject(dir string) bool {
	return isStrictAncestorDir(dir, c.workspace) ||
		slices.ContainsFunc(c.roots, func(root string) bool { return isStrictAncestorDir(dir, root) })
}

func (c *fixtureCollector) walk(ctx context.Context, dir string, mode walkMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	visit := walkVisit{dir: dir, mode: mode}
	if c.visited[visit] {
		return nil
	}
	c.visited[visit] = true
	entries, err := os.ReadDir(dir)
	if err != nil {
		if mode.explicit {
			return err
		}
		c.noteUnreadable(dir, err)
		return nil
	}
	for _, entry := range entries {
		path, name := filepath.Join(dir, entry.Name()), entry.Name()
		if name == ".git" {
			continue
		}
		child := mode
		if entry.IsDir() {
			if c.skipsDir(path, name, mode) {
				continue
			}
			child.testdata = mode.testdata || name == "testdata"
			child.full = mode.full || child.testdata || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")
		} else if !mode.full && strings.HasSuffix(name, ".go") {
			// go list names the Go files that matter; the others belong to
			// packages the selected tests do not build.
			continue
		}
		if !mode.explicit && c.isExcluded(path) {
			continue
		}
		if err := c.addEntry(ctx, path, entry.Type(), child); err != nil {
			return err
		}
	}
	return nil
}

// skipsDir reports whether a subdirectory holds tool state, not fixtures.
func (c *fixtureCollector) skipsDir(path, name string, mode walkMode) bool {
	// path is strictly below the directory being scanned, so this can never
	// drop the scanned root itself.
	if slices.Contains(c.caches, path) {
		return true
	}
	if mode.testdata {
		return false
	}
	switch name {
	case "node_modules":
		if !mode.explicit {
			return true
		}
	case ".worktree", ".worktrees", ".claude", "docs.local":
	default:
		return false
	}
	parent := filepath.Dir(path)
	return parent == c.workspace || slices.Contains(c.roots, parent)
}

func (c *fixtureCollector) isExcluded(path string) bool {
	if len(c.exclude) == 0 {
		return false
	}
	if matchesExcludeFiles(c.dir, c.exclude, relScopePath(c.dir, path)) {
		return true
	}
	return slices.ContainsFunc(c.roots, func(root string) bool {
		return root != c.dir && isStrictAncestorDir(root, path) && matchesExcludeFiles(root, c.exclude, relScopePath(root, path))
	})
}

func (c *fixtureCollector) addEntry(ctx context.Context, path string, kind fs.FileMode, mode walkMode) error {
	switch {
	case kind&fs.ModeSymlink != 0:
		return c.addSymlink(ctx, path, mode)
	case underAny(c.outputs, path):
		return nil
	case kind.IsDir():
		return c.walk(ctx, path, mode)
	case kind.IsRegular():
		if !mode.explicit && isCheckpointJournalFile(path) {
			return nil
		}
		c.addFile(path, mode.explicit)
	default:
		c.notes[path] = []string{"special", kind.String()}
	}
	return nil
}

func (c *fixtureCollector) addFile(path string, mustRead bool) {
	c.files[path] = c.files[path] || mustRead
}

// addSymlink records where a link points and then what it exposes: the target
// file's contents, or the target directory scanned in the link's own mode.
func (c *fixtureCollector) addSymlink(ctx context.Context, path string, mode walkMode) error {
	if isExcludedCheckpointPath(path, c.outputs) {
		return nil
	}
	target, err := os.Readlink(path)
	if err != nil {
		if mode.explicit {
			return err
		}
		c.noteUnreadable(path, err)
		return nil
	}
	c.notes[path] = []string{"symlink", target}
	info, err := os.Stat(path)
	if err != nil {
		return nil // A dangling link has no contents beyond its target string.
	}
	if info.Mode().IsRegular() {
		c.addFile(path, mode.explicit)
		return nil
	}
	if !info.IsDir() {
		return nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil
	}
	if c.aboveProject(real) {
		c.escaping = append(c.escaping, path)
		return nil
	}
	if slices.Contains(c.caches, real) || slices.Contains(strings.Split(filepath.ToSlash(real), "/"), ".git") {
		return nil
	}
	name := filepath.Base(path)
	mode.testdata = mode.testdata || name == "testdata"
	mode.full = mode.full || mode.testdata || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")
	if !c.insideModule(real) {
		// No go list output covers Go files outside the local modules.
		mode.full = true
	}
	return c.walk(ctx, real, mode)
}

// isCheckpointJournalFile reports whether path begins with a targeted-mutation
// checkpoint journal header so sibling shard journals in the module root do not
// invalidate each other's fingerprints.
func isCheckpointJournalFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var buf [256]byte
	n, err := f.Read(buf[:])
	if n == 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return false
	}
	line := buf[:n]
	if nl := bytes.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	return bytes.HasPrefix(line, []byte(`{"version":1,"fingerprint":"`))
}

func (c *fixtureCollector) insideModule(path string) bool {
	return slices.ContainsFunc(c.roots, func(root string) bool { return path == root || isStrictAncestorDir(root, path) })
}

func (c *fixtureCollector) noteUnreadable(path string, cause error) {
	if errors.Is(cause, fs.ErrNotExist) {
		return // Removed while scanning.
	}
	mode := "unknown"
	if info, err := os.Lstat(path); err == nil {
		mode = info.Mode().String()
	}
	c.notes[path] = append(c.notes[path], "unreadable", mode)
	c.unreadable = append(c.unreadable, path)
}

// writeTo hashes required files and everything collected, in path order. It
// returns the digests of the project's own files for the journal header.
func (c *fixtureCollector) writeTo(ctx context.Context, state hash.Hash, required []string) (string, error) {
	digests := c.newFileDigests()
	add := func(path string, write func(hash.Hash) error) error {
		file := sha256.New()
		if err := write(file); err != nil {
			return err
		}
		sum := hex.EncodeToString(file.Sum(nil))
		writeHash(state, sum)
		digests.add(path, sum)
		return nil
	}
	hashed := make(map[string]bool, len(required))
	for _, path := range sortedUnique(required) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if path == c.journal {
			continue
		}
		hashed[path] = true
		if err := add(path, func(file hash.Hash) error { return hashFile(file, path) }); err != nil {
			return "", err
		}
	}
	paths := make([]string, 0, len(c.files))
	for path := range c.files {
		if !hashed[path] {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := add(path, func(file hash.Hash) error { return hashRegularFile(file, path) }); err != nil {
			if c.files[path] {
				return "", err
			}
			c.noteUnreadable(path, err)
		}
	}
	noted := make([]string, 0, len(c.notes))
	for path := range c.notes {
		noted = append(noted, path)
	}
	slices.Sort(noted)
	for _, path := range noted {
		_ = add(path, func(file hash.Hash) error {
			writeHash(file, "note")
			writeHash(file, path)
			for _, field := range c.notes[path] {
				writeHash(file, field)
			}
			return nil
		})
	}
	return digests.encode(), nil
}

// fileDigests collects the digests of files inside the local modules and the
// included paths. Files of the toolchain and of downloaded modules are left out:
// the Go version and go.mod already name a change there.
type fileDigests struct {
	collector *fixtureCollector
	dirs      map[string]string
	sums      map[string]string
}

func (c *fixtureCollector) newFileDigests() *fileDigests {
	return &fileDigests{collector: c, dirs: make(map[string]string), sums: make(map[string]string)}
}

func (d *fileDigests) add(path, sum string) {
	c := d.collector
	dir := filepath.Dir(path)
	real, known := d.dirs[dir]
	if !known {
		real = canonicalScopePath(dir)
		d.dirs[dir] = real
	}
	real = filepath.Join(real, filepath.Base(path))
	if !c.files[path] && (!c.insideModule(real) || slices.ContainsFunc(c.caches, func(cache string) bool { return isStrictAncestorDir(cache, real) })) {
		return
	}
	// A symlink has one digest for its target string and one for the contents.
	name := relScopePath(c.dir, real)
	d.sums[name] = stableHash(d.sums[name], sum)
}

func (d *fileDigests) encode() string { return checkpoint.EncodeFileDigests(d.sums) }

func (c *fixtureCollector) warn(out io.Writer) {
	if out == nil {
		return
	}
	describe := func(paths []string) string {
		quoted := make([]string, 0, len(paths))
		for _, path := range sortedUnique(paths) {
			quoted = append(quoted, fmt.Sprintf("%q", relScopePath(c.dir, path)))
		}
		return summarizeList(quoted, 5)
	}
	if len(c.unreadable) > 0 {
		fmt.Fprintf(out, "warning: cannot read %s while fingerprinting checkpoint inputs; content changes there will not invalidate the checkpoint\n", describe(c.unreadable))
	}
	if len(c.escaping) > 0 {
		fmt.Fprintf(out, "warning: not following directory symlink(s) above the module or workspace root: %s; pass --checkpoint-include for the files tests read through them\n", describe(c.escaping))
	}
}

// underAny reports whether path is one of the listed paths or below one.
func underAny(listed map[string]bool, path string) bool {
	if listed[path] {
		return true
	}
	for parent := range listed {
		if strings.HasPrefix(path, parent+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
