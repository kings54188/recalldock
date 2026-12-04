//go:build windows

package continuity

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// acquireVerifiedLock opens lockPath on Windows while rejecting reparse points /
// symlinks, acquires an exclusive byte-range lock via LockFileEx (automatically
// released by the OS kernel if the owning process crashes), and verifies that
// the locked handle matches the path's current (VolumeSerialNumber, FileIndex)
// identity without deleting lock files.
func acquireVerifiedLock(ctx context.Context, lockPath string) (*os.File, error) {
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if info, err := os.Lstat(lockPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return nil, ErrSymlinkRejected
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}

		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}

		var fdInfo windows.ByHandleFileInformation
		if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &fdInfo); err != nil {
			_ = f.Close()
			return nil, err
		}
		if fdInfo.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			_ = f.Close()
			return nil, ErrSymlinkRejected
		}

		var ol windows.Overlapped
		for {
			err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
			if err == nil {
				break
			}
			if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
				_ = f.Close()
				return nil, err
			}
			if err := waitFileLock(ctx); err != nil {
				_ = f.Close()
				return nil, err
			}
		}

		pathID, ok := windowsPathFileID(lockPath)
		if !ok || pathID != fileIDKey(fdInfo) {
			_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
			_ = f.Close()
			continue
		}
		return f, nil
	}
	return nil, ErrLockInodeMismatch
}

type winFileID struct {
	vol uint32
	hi  uint32
	lo  uint32
}

func fileIDKey(info windows.ByHandleFileInformation) winFileID {
	return winFileID{vol: info.VolumeSerialNumber, hi: info.FileIndexHigh, lo: info.FileIndexLow}
}

func windowsPathFileID(path string) (winFileID, bool) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return winFileID{}, false
	}
	h, err := windows.CreateFile(
		ptr,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return winFileID{}, false
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return winFileID{}, false
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return winFileID{}, false
	}
	return fileIDKey(info), true
}

func releaseVerifiedLock(f *os.File) {
	if f == nil {
		return
	}
	var ol windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	_ = f.Close()
}

// syncDir Boundary Note (Windows / NTFS):
// Unlike POSIX filesystems where fsync on the parent directory fd flushes the
// directory entry after rename, Windows does not expose a portable directory
// FlushFileBuffers contract to unprivileged Go callers. File payload durability
// is enforced via tf.Sync() (FlushFileBuffers) before os.Rename, while NTFS
// directory entry visibility relies on NTFS metadata journaling (not claimed as
// hardware power-loss proof without storage-level write-through testing).
func syncDir(_ string) error {
	return nil
}
