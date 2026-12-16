package gateway

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func resolveExistingRoot(path string) (string, error) {
	// Opening the target follows junctions, which EvalSymlinks sees as irregular files.
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	buffer := make([]uint16, windows.MAX_PATH)
	for {
		// Zero requests a normalized DOS path.
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(file.Fd()), &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		if n >= uint32(len(buffer)) {
			buffer = make([]uint16, n)
			continue
		}

		resolved := windows.UTF16ToString(buffer[:n])
		if suffix, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
			resolved = `\\` + suffix
		} else {
			resolved = strings.TrimPrefix(resolved, `\\?\`)
		}
		if !filepath.IsAbs(resolved) {
			return "", &os.PathError{Op: "resolve root", Path: path, Err: os.ErrInvalid}
		}
		return cleanRootPath(resolved), nil
	}
}
