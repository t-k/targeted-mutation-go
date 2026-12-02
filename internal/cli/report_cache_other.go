//go:build !unix

package cli

import (
	"fmt"
	"os"
)

func verifyCacheDirSecurity(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("cache directory %q is not a real directory", dir)
	}
	return nil
}

func openRegularNoFollow(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cached report %q is not a regular file", name)
	}
	return root.Open(name)
}
