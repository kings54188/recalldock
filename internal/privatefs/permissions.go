// Package privatefs checks the private SQLite files shared by the two stores.
package privatefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// DataDir permits a configured directory alias but pins subsequent paths to
// the resolved directory. Never chmod an unrelated directory through a link.
func DataDir(dir string, write bool) (string, error) {
	if _, err := os.Lstat(dir); err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("resolve data directory symlinks: %w", err)
	}
	target, err := os.Lstat(real)
	if err != nil {
		return "", err
	}
	if !target.IsDir() {
		return "", fmt.Errorf("data path %q must resolve to a directory", dir)
	}
	if err := checkMode(real, target, 0700, write); err != nil {
		return "", err
	}
	return real, nil
}

// SQLiteFiles checks every existing member before SQLite can follow a link.
func SQLiteFiles(path string, write bool) error {
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("SQLite path %q must be a regular file, not a symlink", name)
		}
		if err := checkMode(name, info, 0600, write); err != nil {
			return err
		}
	}
	return nil
}
