//go:build !windows

package continuity

import (
	"context"
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// acquireVerifiedLock opens lockPath without following symlinks, acquires an
// exclusive advisory flock, and verifies that the locked descriptor still points
// to the same inode currently at lockPath (handling stale crashed holders via
// kernel fd release without ever unlinking active lock files).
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

		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, err
		}
		for {
			err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			if err == nil {
				break
			}
			if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
				_ = f.Close()
				return nil, err
			}
			if err := waitFileLock(ctx); err != nil {
				_ = f.Close()
				return nil, err
			}
		}

		fdInfo, err1 := f.Stat()
		pathInfo, err2 := os.Lstat(lockPath)
		if err1 != nil || err2 != nil || !os.SameFile(fdInfo, pathInfo) {
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
			_ = f.Close()
			continue
		}
		return f, nil
	}
	return nil, ErrLockInodeMismatch
}

func releaseVerifiedLock(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	df, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer df.Close()
	return df.Sync()
}
