package campaign

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/t-k/targeted-mutation-go/internal/target"
)

// previousTestFiles overlays the base revision's tests on the current project.
// Nil data marks a test file that did not exist in that revision.
func previousTestFiles(ctx context.Context, dir, revision string) ([]target.Replacement, error) {
	return previousMatchingFiles(ctx, dir, revision, ":(glob)**/*_test.go", prTestPath, false)
}

// previousTestdataFiles returns Git-tracked and untracked testdata/ changes
// between revision and the working tree.
func previousTestdataFiles(ctx context.Context, dir, revision string) ([]target.Replacement, error) {
	return previousMatchingFiles(ctx, dir, revision, ":(glob)**/testdata/**", prTestdataPath, true)
}

// With links set, an entry that is or was a symlink is reported as a change
// without content, so a symlink-only fixture change still selects its package.
func previousMatchingFiles(ctx context.Context, dir, revision, pathspec string, validate func(root, name string, link bool) (string, error), links bool) ([]target.Replacement, error) {
	if revision == "" {
		return nil, nil
	}
	root, commit, err := gitBase(ctx, dir, revision)
	if err != nil {
		return nil, err
	}
	tracked, err := git(ctx, root, "diff", "--raw", "--no-ext-diff", "--no-renames", "--diff-filter=AMDT", "-z", commit, "--", pathspec)
	if err != nil {
		return nil, err
	}
	untracked, err := git(ctx, root, "ls-files", "--others", "--exclude-standard", "-z", "--", pathspec)
	if err != nil {
		return nil, err
	}
	selected := make(map[string]target.Replacement)
	if len(tracked) != 0 {
		pairs := strings.Split(strings.TrimSuffix(string(tracked), "\x00"), "\x00")
		if len(pairs)%2 != 0 {
			return nil, fmt.Errorf("malformed Git test diff")
		}
		for i := 0; i < len(pairs); i += 2 {
			meta, name := strings.Fields(pairs[i]), pairs[i+1]
			if len(meta) != 5 || !strings.HasPrefix(meta[0], ":") {
				return nil, fmt.Errorf("malformed Git test diff for %q", name)
			}
			oldMode, newMode := strings.TrimPrefix(meta[0], ":"), meta[1]
			link := oldMode == "120000" || newMode == "120000"
			known := func(mode string) bool {
				return mode == "000000" || regularGitFile(mode) || links && mode == "120000"
			}
			if !known(oldMode) || !known(newMode) {
				continue
			}
			path, err := validate(root, name, link)
			if err != nil {
				return nil, err
			}
			if path == "" {
				continue
			}
			replacement := target.Replacement{Path: path}
			if regularGitFile(oldMode) && !link {
				data, err := git(ctx, root, "show", commit+":"+name)
				if err != nil {
					return nil, err
				}
				replacement.Data = append([]byte{}, data...)
			}
			selected[path] = replacement
		}
	}
	for name := range strings.SplitSeq(string(untracked), "\x00") {
		// An untracked fixture may itself be a symlink; it is never followed.
		path, err := validate(root, name, links)
		if err != nil {
			return nil, err
		}
		if _, exists := selected[path]; path != "" && !exists {
			selected[path] = target.Replacement{Path: path}
		}
	}
	result := make([]target.Replacement, 0, len(selected))
	for _, replacement := range selected {
		result = append(result, replacement)
	}
	slices.SortFunc(result, func(a, b target.Replacement) int { return strings.Compare(a.Path, b.Path) })
	return result, nil
}

func regularGitFile(mode string) bool { return mode == "100644" || mode == "100755" }

// Neither an overlay key nor one of its parents may follow a symlink. Missing
// paths are expected when the working tree deleted a file or its directory.
func prTestPath(root, name string, _ bool) (string, error) {
	name = filepath.FromSlash(name)
	if !filepath.IsLocal(name) || name != filepath.Clean(name) || !strings.HasSuffix(name, "_test.go") {
		return "", nil
	}
	return prSafePath(root, name, false)
}

func prTestdataPath(root, name string, link bool) (string, error) {
	if strings.ContainsRune(name, '\\') {
		return "", nil
	}
	name = filepath.FromSlash(name)
	if !filepath.IsLocal(name) || name != filepath.Clean(name) {
		return "", nil
	}
	if _, ok := testdataOwnerDir(root, filepath.Join(root, name)); !ok {
		return "", nil
	}
	return prSafePath(root, name, link)
}

// With link set, the final element may itself be a symlink (never a parent).
func prSafePath(root, name string, link bool) (string, error) {
	path := root
	parts := strings.Split(name, string(filepath.Separator))
	for i, part := range parts {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return filepath.Join(root, name), nil
		}
		if err != nil {
			return "", fmt.Errorf("inspect test path %q: %w", name, err)
		}
		if i == len(parts)-1 {
			if !info.Mode().IsRegular() && !(link && info.Mode()&os.ModeSymlink != 0) {
				return "", nil
			}
		} else if !info.IsDir() {
			return "", nil
		}
	}
	return path, nil
}

// testdataOwnerDir returns the package directory immediately containing a
// "testdata" path component within root, or ("", false) when path is not under
// a testdata/ directory inside root.
func testdataOwnerDir(root, path string) (string, bool) {
	cleanRoot := filepath.Clean(root)
	cleanPath := filepath.Clean(path)
	rel, err := filepath.Rel(cleanRoot, cleanPath)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	sep := string(filepath.Separator)
	parts := strings.Split(rel, sep)
	for i, part := range parts {
		if part == "testdata" && i < len(parts)-1 {
			if i == 0 {
				return cleanRoot, true
			}
			return filepath.Join(cleanRoot, strings.Join(parts[:i], sep)), true
		}
	}
	return "", false
}

// restorePreviousTestdata materializes pkgDir/testdata from revision into
// destDir/testdata. Regular files go through the checkout filters (smudge,
// LFS, eol) like a real checkout. A symlink is recreated only when its target
// stays inside destDir; entries that cannot be restored faithfully are
// returned as notes so a later failure can explain itself.
func restorePreviousTestdata(ctx context.Context, repoDir, revision, pkgDir, destDir string) (bool, []string, error) {
	gitRoot, commit, err := gitBase(ctx, repoDir, revision)
	if err != nil {
		return false, nil, err
	}
	relPkg, err := filepath.Rel(gitRoot, pkgDir)
	if err != nil || !filepath.IsLocal(relPkg) && relPkg != "." {
		return false, nil, nil
	}
	relTestdata := "testdata"
	if relPkg != "." {
		relTestdata = filepath.ToSlash(filepath.Join(relPkg, "testdata"))
	}
	tree, err := git(ctx, gitRoot, "ls-tree", "-r", "-z", "--full-tree", commit, "--", relTestdata)
	if err != nil {
		return false, nil, err
	}
	if len(tree) == 0 {
		return false, nil, nil
	}
	prefix := relTestdata + "/"
	// Every write goes through an os.Root on destDir/testdata, which refuses
	// to follow a link out of that directory. Regular files are written
	// first and symlinks last, so a file path can never pass through a link
	// restored from the same tree (for example "Sub" -> "../real" next to
	// "sub/victim.txt" on a case-insensitive file system).
	testdataDir := filepath.Join(destDir, "testdata")
	if err := os.Mkdir(testdataDir, 0700); err != nil {
		return false, nil, err
	}
	root, err2 := os.OpenRoot(testdataDir)
	if err2 != nil {
		return false, nil, err2
	}
	defer root.Close()
	type link struct{ name, subPath, object string }
	var links []link
	restored := false
	var notes []string
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(tree), "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		meta, name, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 {
			continue
		}
		sub, ok := strings.CutPrefix(name, prefix)
		if !ok || sub == "" || strings.ContainsRune(sub, '\\') {
			continue
		}
		subPath := filepath.FromSlash(sub)
		if !filepath.IsLocal(subPath) || subPath != filepath.Clean(subPath) {
			notes = append(notes, fmt.Sprintf("%s: unsafe path, not restored", name))
			continue
		}
		mode := fields[0]
		if !regularGitFile(mode) && mode != "120000" {
			notes = append(notes, fmt.Sprintf("%s: Git mode %s (submodule or special entry), not restored", name, mode))
			continue
		}
		if mode == "120000" {
			links = append(links, link{name: name, subPath: subPath, object: fields[2]})
			continue
		}
		data, err := catFileFiltered(ctx, gitRoot, commit, name)
		if err != nil {
			if ctx.Err() != nil {
				return false, notes, ctx.Err()
			}
			notes = append(notes, fmt.Sprintf("%s: checkout filter failed, not restored: %v", name, err))
			continue
		}
		if bytes.HasPrefix(data, []byte("version https://git-lfs.github.com/spec/")) {
			notes = append(notes, fmt.Sprintf("%s: restored as a Git LFS pointer; the LFS object was not available", name))
		}
		perm := os.FileMode(0600)
		if mode == "100755" {
			perm = 0700
		}
		if err := root.MkdirAll(filepath.Dir(subPath), 0700); err != nil {
			notes = append(notes, fmt.Sprintf("%s: cannot create directory, not restored: %v", name, err))
			continue
		}
		if err := root.WriteFile(subPath, data, perm); err != nil {
			notes = append(notes, fmt.Sprintf("%s: cannot write, not restored: %v", name, err))
			continue
		}
		restored = true
	}
	for _, l := range links {
		target, err := git(ctx, gitRoot, "cat-file", "blob", l.object)
		if err != nil {
			return false, notes, err
		}
		linkTarget := string(target)
		if !symlinkStaysInside(destDir, filepath.Join(testdataDir, l.subPath), linkTarget) {
			notes = append(notes, fmt.Sprintf("%s: symlink to %q leaves the package directory, not restored", l.name, linkTarget))
			continue
		}
		if err := root.MkdirAll(filepath.Dir(l.subPath), 0700); err != nil {
			notes = append(notes, fmt.Sprintf("%s: cannot create directory, not restored: %v", l.name, err))
			continue
		}
		// Never replaces an existing entry, including a case-folded twin.
		if err := root.Symlink(filepath.FromSlash(linkTarget), l.subPath); err != nil {
			notes = append(notes, fmt.Sprintf("%s: cannot create symlink: %v", l.name, err))
			continue
		}
		restored = true
	}
	return restored, notes, nil
}

// catFileFiltered returns the blob as a checkout of commit would write it:
// filters are chosen by the .gitattributes of commit, not of the working tree
// (Git 2.40+). Older Git falls back to the working tree's attributes.
func catFileFiltered(ctx context.Context, root, commit, name string) ([]byte, error) {
	data, err := git(ctx, root, "--attr-source="+commit, "cat-file", "--filters", commit+":"+name)
	// Only an unsupported option falls back. A real filter failure must
	// surface: retrying with the working tree's attributes could succeed with
	// different bytes and silently test the wrong fixture.
	if err != nil && ctx.Err() == nil && gitRejectsAttrSource(err) {
		return git(ctx, root, "cat-file", "--filters", commit+":"+name)
	}
	return data, err
}

func gitRejectsAttrSource(err error) bool {
	text := err.Error()
	return strings.Contains(text, "unknown option: --attr-source") || strings.Contains(text, "Unknown option: --attr-source")
}

// symlinkStaysInside reports whether a relative symlink at linkPath pointing
// to target resolves lexically inside root. Absolute targets are rejected, and
// so is any target that is not in clean form: "sibling/../../x" is lexically
// inside root, but when sibling is a mirrored symlink the kernel resolves ".."
// from the link's destination and leaves root.
func symlinkStaysInside(root, linkPath, target string) bool {
	if target == "" || path.Clean(target) != target || strings.ContainsRune(target, 0) || strings.ContainsRune(target, '\\') || path.IsAbs(target) || filepath.IsAbs(filepath.FromSlash(target)) || filepath.VolumeName(filepath.FromSlash(target)) != "" {
		return false
	}
	resolved := filepath.Join(filepath.Dir(linkPath), filepath.FromSlash(target))
	rel, err := filepath.Rel(root, resolved)
	return err == nil && filepath.IsLocal(rel)
}

// mirrorPackageDir recreates every entry of the current package directory
// except testdata/ inside dest, so tests that read sibling fixtures still find
// them while testdata/ comes from the base revision. Entries are symlinked;
// this exposes nothing beyond a normal run, whose cwd is the package directory
// itself. When symlinks are unavailable (e.g. Windows without the privilege)
// the entry is copied instead.
func mirrorPackageDir(src, dest string) ([]string, error) {
	entries, err := os.ReadDir(src)
	if err != nil {
		return nil, err
	}
	var notes []string
	for _, entry := range entries {
		// Case-insensitive file systems (default APFS, NTFS) resolve
		// "Testdata" and "testdata" to the same entry: a mirrored link under
		// either spelling would make the restore write into the real tree.
		if strings.EqualFold(entry.Name(), "testdata") {
			continue
		}
		from, to := filepath.Join(src, entry.Name()), filepath.Join(dest, entry.Name())
		if err := os.Symlink(from, to); err == nil {
			continue
		}
		skipped, err := copyTree(from, to, dest)
		if err != nil {
			return notes, err
		}
		notes = append(notes, skipped...)
	}
	return notes, nil
}

// copyTree copies from to to, skipping the subtree at exclude: when the
// scratch directory lives inside the package being mirrored (a repository-
// local TEMP), the copy would otherwise descend into its own destination.
func copyTree(from, to, exclude string) ([]string, error) {
	if filepath.Clean(from) == filepath.Clean(exclude) {
		return nil, nil
	}
	info, err := os.Lstat(from)
	if err != nil {
		return nil, err
	}
	switch {
	case info.Mode().IsRegular():
		data, err := os.ReadFile(from)
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(to, data, info.Mode().Perm()&0700|0600)
	case info.IsDir():
		if err := os.MkdirAll(to, 0700); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(from)
		if err != nil {
			return nil, err
		}
		var notes []string
		for _, entry := range entries {
			skipped, err := copyTree(filepath.Join(from, entry.Name()), filepath.Join(to, entry.Name()), exclude)
			if err != nil {
				return notes, err
			}
			notes = append(notes, skipped...)
		}
		return notes, nil
	default:
		return []string{fmt.Sprintf("%s: not a regular file or directory, not mirrored", from)}, nil
	}
}
