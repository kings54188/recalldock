package filelock

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func openLockFile(path string, create bool) (*os.File, error) {
	name, err := windowsLockPath(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	disposition := uint32(windows.OPEN_EXISTING)
	if create {
		disposition = windows.OPEN_ALWAYS
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, disposition,
		windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// CreateFile needs an extended path for long names on Windows configurations
// that enforce MAX_PATH. os.OpenFile handles this for its own calls.
func windowsLockPath(path string) (*uint16, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if len(absolute) >= 248 {
		switch {
		case strings.HasPrefix(absolute, "\\\\?\\"), strings.HasPrefix(absolute, "\\\\.\\"), strings.HasPrefix(absolute, "\\??\\"):
		case strings.HasPrefix(absolute, "\\\\"):
			absolute = "\\\\?\\UNC\\" + absolute[2:]
		default:
			absolute = "\\\\?\\" + absolute
		}
	}
	return windows.UTF16PtrFromString(absolute)
}

func tryLock(f *os.File) error {
	var offset windows.Overlapped
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
	if err == windows.ERROR_LOCK_VIOLATION {
		return ErrUnavailable
	}
	return err
}

func unlock(f *os.File) error {
	var offset windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &offset)
}
