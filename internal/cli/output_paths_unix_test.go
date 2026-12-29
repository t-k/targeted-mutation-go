//go:build unix

package cli

import (
	"path/filepath"
	"syscall"
	"testing"
)

func TestReportFileRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	checkRejectedReport(t, path)
}
