//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/t-k/targeted-mutation-go/internal/campaign"
)

func TestCacheSecurityRejectsGroupWritableAndSymlinkDirAndFIFO(t *testing.T) {
	// 1. Group-writable cache root must be rejected on read and write.
	sharedRoot := filepath.Join(t.TempDir(), "shared-cache")
	if err := os.MkdirAll(sharedRoot, 0775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sharedRoot, 0775); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMT_CACHE_DIR", sharedRoot)
	proj := t.TempDir()
	if err := writeLastReportCache(proj, campaign.Report{Schema: 1}); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Fatalf("expected group-writable cache root rejection, got: %v", err)
	}

	// 2. Symlinked cache root must be rejected without creating reports/ in the link target.
	linkParent := t.TempDir()
	linkTarget := t.TempDir()
	symlinkRoot := filepath.Join(linkParent, "cache-link")
	if err := os.Symlink(linkTarget, symlinkRoot); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMT_CACHE_DIR", symlinkRoot)
	if err := writeLastReportCache(proj, campaign.Report{Schema: 1}); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("expected symlinked cache root rejection, got: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(linkTarget, "reports")); !os.IsNotExist(err) {
		t.Fatalf("writeLastReportCache must not create reports/ inside symlink target, stat err=%v", err)
	}

	// 3. Symlinked reports directory must be rejected.
	realRoot := t.TempDir()
	targetDir := t.TempDir()
	if err := os.Symlink(targetDir, filepath.Join(realRoot, "reports")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMT_CACHE_DIR", realRoot)
	if err := writeLastReportCache(proj, campaign.Report{Schema: 1}); err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("expected symlinked reports dir rejection, got: %v", err)
	}

	// 3. FIFO at cached report path must fail without blocking.
	fifoRoot := t.TempDir()
	t.Setenv("TMT_CACHE_DIR", fifoRoot)
	p, err := cachedReportPath(proj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(p, 0600); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	if _, err := readCachedReport(p); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected FIFO rejection without blocking, got: %v", err)
	}
}
