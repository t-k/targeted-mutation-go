//go:build unix

package cli

import (
	"fmt"
	"os"
	"syscall"
)

func verifyCacheDirSecurity(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("cache directory %q is not a real directory", dir)
	}
	if info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("cache directory %q is writable by group or others (mode %04o)", dir, info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if int(st.Uid) != os.Geteuid() {
			return fmt.Errorf("cache directory %q is not owned by the current user", dir)
		}
	}
	return nil
}

func openRegularNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
