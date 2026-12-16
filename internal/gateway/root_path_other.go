//go:build !windows

package gateway

import "path/filepath"

func resolveExistingRoot(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}
