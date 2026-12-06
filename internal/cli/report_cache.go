package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

const (
	maxCachedReportBytes = 64 << 20
	maxParentWalkDepth   = 32
)

var reportCacheMaxBytes int64 = maxCachedReportBytes

var errCacheSizeLimitExceeded = errors.New("cache size limit exceeded")

type limitedWriter struct {
	w         io.Writer
	remaining int64
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > lw.remaining {
		return 0, errCacheSizeLimitExceeded
	}
	n, err := lw.w.Write(p)
	lw.remaining -= int64(n)
	return n, err
}

func reportCacheRoot() (string, error) {
	if custom := strings.TrimSpace(os.Getenv("TMT_CACHE_DIR")); custom != "" {
		return filepath.Abs(custom)
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "targeted-mutation-go"), nil
}

func canonicalProjectDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return filepath.Clean(abs), nil
}

func cachedReportPath(dir string) (string, error) {
	root, err := reportCacheRoot()
	if err != nil {
		return "", err
	}
	canon, err := canonicalProjectDir(dir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canon))
	return filepath.Join(root, "reports", hex.EncodeToString(sum[:])+".json"), nil
}

func ensureSafeReportsDir(reportsDir string) error {
	cacheRoot := filepath.Dir(reportsDir)
	// If cacheRoot already exists, verify it before MkdirAll so we never create
	// subdirectories through a symlinked or group/world-writable cache root.
	if _, err := os.Lstat(cacheRoot); err == nil {
		if err := verifyCacheDirSecurity(cacheRoot); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(reportsDir); err == nil {
		if err := verifyCacheDirSecurity(reportsDir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(reportsDir, 0700); err != nil {
		return err
	}
	if err := verifyCacheDirSecurity(cacheRoot); err != nil {
		return err
	}
	return verifyCacheDirSecurity(reportsDir)
}

func writeLastReportCache(dir string, report campaign.Report) error {
	return writeReportCacheEntry(dir, report)
}

// writeReportCacheEntry atomically publishes payload as the cache entry for
// dir after verifying that the cache directories are private to this user.
func writeReportCacheEntry(dir string, payload any) error {
	finalPath, err := cachedReportPath(dir)
	if err != nil {
		return err
	}
	reportsDir := filepath.Dir(finalPath)
	if err := ensureSafeReportsDir(reportsDir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(reportsDir, "report-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	lw := &limitedWriter{w: tmp, remaining: reportCacheMaxBytes}
	enc := json.NewEncoder(lw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		_ = tmp.Close()
		if errors.Is(err, errCacheSizeLimitExceeded) {
			return fmt.Errorf("report exceeds %d-byte cache limit", reportCacheMaxBytes)
		}
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, finalPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// reportCacheTombstone marks the cache entry of a directory whose latest
// analyze run did not leave a cacheable report. Keeping an entry at the exact
// key (instead of deleting it) also stops explain from falling back to a
// parent directory's older report.
type reportCacheTombstone struct {
	Invalidated string `json:"tmt_cache_invalidated"`
	At          string `json:"at"`
	Dir         string `json:"dir"`
}

// parseReportCacheTombstone reports whether data is a cache tombstone.
func parseReportCacheTombstone(data []byte) (reportCacheTombstone, bool) {
	var t reportCacheTombstone
	if err := json.Unmarshal(data, &t); err != nil || t.Invalidated == "" {
		return reportCacheTombstone{}, false
	}
	return t, true
}

// invalidateLastReportCache replaces the cached report for dir with a
// tombstone so explain never serves a report older than the latest analyze
// run, and never falls back to a parent directory's report instead.
func invalidateLastReportCache(dir, reason string) error {
	canon, err := canonicalProjectDir(dir)
	if err != nil {
		return err
	}
	writeErr := writeReportCacheEntry(dir, reportCacheTombstone{
		Invalidated: reason,
		At:          time.Now().UTC().Format(time.RFC3339),
		Dir:         canon,
	})
	if writeErr == nil {
		return nil
	}
	// Could not write the tombstone: at least remove the stale report.
	if rmErr := removeCachedReport(dir); rmErr != nil {
		return errors.Join(writeErr, rmErr)
	}
	return nil
}

// removeCachedReport deletes the cache entry for dir through a verified,
// non-symlinked reports directory so it can never delete files elsewhere.
func removeCachedReport(dir string) error {
	finalPath, err := cachedReportPath(dir)
	if err != nil {
		return err
	}
	reportsDir := filepath.Dir(finalPath)
	if _, err := os.Lstat(reportsDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := verifyCacheDirSecurity(filepath.Dir(reportsDir)); err != nil {
		return err
	}
	if err := verifyCacheDirSecurity(reportsDir); err != nil {
		return err
	}
	root, err := os.OpenRoot(reportsDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(filepath.Base(finalPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func hasProjectRootMarker(dir string) (hasGit, hasGoWork, hasGoMod bool) {
	return fileExists(filepath.Join(dir, ".git")),
		fileExists(filepath.Join(dir, "go.work")),
		fileExists(filepath.Join(dir, "go.mod"))
}

// goWorkContainsDir reports whether targetDir is equal to or nested inside one
// of the `use` directories declared in workDir/go.work.
func goWorkContainsDir(workDir, targetDir string) bool {
	f, err := os.Open(filepath.Join(workDir, "go.work"))
	if err != nil {
		return false
	}
	defer f.Close()

	canonTarget, err := canonicalProjectDir(targetDir)
	if err != nil {
		return false
	}

	inUseBlock := false
	scanner := bufio.NewScanner(io.LimitReader(f, 1<<20))
	for scanner.Scan() {
		line := scanner.Text()
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var dirToken string
		if inUseBlock {
			if strings.HasPrefix(line, ")") {
				inUseBlock = false
				continue
			}
			fields := strings.Fields(line)
			if len(fields) > 0 {
				dirToken = fields[0]
			}
		} else if after, ok := strings.CutPrefix(line, "use"); ok && (after == "" || after[0] == ' ' || after[0] == '\t' || after[0] == '(') {
			rest := strings.TrimSpace(after)
			if strings.HasPrefix(rest, "(") {
				inUseBlock = true
				rest = strings.TrimSpace(strings.TrimPrefix(rest, "("))
				if rest == "" || strings.HasPrefix(rest, ")") {
					if strings.HasPrefix(rest, ")") {
						inUseBlock = false
					}
					continue
				}
			}
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				dirToken = fields[0]
			}
		}
		if dirToken == "" {
			continue
		}
		if unq, err := strconv.Unquote(dirToken); err == nil {
			dirToken = unq
		}
		candidate := dirToken
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(workDir, candidate)
		}
		canonUse, err := canonicalProjectDir(candidate)
		if err != nil {
			continue
		}
		if canonTarget == canonUse || strings.HasPrefix(canonTarget, canonUse+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func findCachedReportPath(dir string) (string, bool) {
	canon, err := canonicalProjectDir(dir)
	if err != nil {
		return "", false
	}
	if path, err := cachedReportPath(canon); err == nil {
		if _, statErr := os.Lstat(path); statErr == nil {
			return path, true
		}
	}
	return findParentCachedReportPath(canon)
}

// findParentCachedReportPath looks for an eligible enclosing project's cache
// entry, never crossing repository or workspace boundaries.
func findParentCachedReportPath(dir string) (string, bool) {
	canon, err := canonicalProjectDir(dir)
	if err != nil {
		return "", false
	}
	startGit, startGoWork, startGoMod := hasProjectRootMarker(canon)
	// Never cross out of an independent repository or workspace root.
	if startGit || startGoWork {
		return "", false
	}
	seenGoMod := startGoMod
	cur := canon
	for range maxParentWalkDepth {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
		hasGit, hasGoWork, hasGoMod := hasProjectRootMarker(cur)
		if !hasGit && !hasGoWork && !hasGoMod {
			continue
		}
		eligible := false
		if hasGoWork && goWorkContainsDir(cur, canon) {
			eligible = true
		} else if !seenGoMod && (hasGoMod || hasGit) {
			eligible = true
		}
		if eligible {
			if path, err := cachedReportPath(cur); err == nil {
				if _, statErr := os.Lstat(path); statErr == nil {
					return path, true
				}
			}
		}
		if hasGoMod {
			seenGoMod = true
		}
		// Stop at repository or workspace boundaries so independent nested projects
		// never fall back to an outer project's cached report.
		if hasGit || hasGoWork {
			break
		}
	}
	return "", false
}

func readCachedReport(path string) ([]byte, error) {
	reportsDir := filepath.Dir(path)
	cacheRoot := filepath.Dir(reportsDir)
	if err := verifyCacheDirSecurity(cacheRoot); err != nil {
		return nil, err
	}
	if err := verifyCacheDirSecurity(reportsDir); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(reportsDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	base := filepath.Base(path)
	f, err := openRegularNoFollow(root, base)
	if err != nil {
		return nil, fmt.Errorf("cached report %q is not a regular file: %w", path, err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("cached report %q is not a regular file", path)
	}
	if finfo.Size() > reportCacheMaxBytes {
		return nil, fmt.Errorf("cached report %q exceeds %d bytes", path, reportCacheMaxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, reportCacheMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > reportCacheMaxBytes {
		return nil, fmt.Errorf("cached report %q exceeds %d bytes", path, reportCacheMaxBytes)
	}
	return data, nil
}
