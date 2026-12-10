// Package filelock provides nonblocking exclusive file locks.
// Lock files persist so all cooperating writers lock the same file.
package filelock

import (
	"errors"
	"io/fs"
	"os"
	"sync"
)

// ErrUnavailable indicates that another handle already holds the lock.
var ErrUnavailable = errors.New("advisory lock is held")

var errNotRegular = errors.New("lock path must be a regular file")

// Lock holds an exclusive lock until Release or process exit.
// A Lock must not be copied.
type Lock struct {
	file *os.File
	once sync.Once
	err  error
}

// TryAcquire opens or creates path and tries to lock it without waiting.
// The parent directory must already exist.
func TryAcquire(path string) (*Lock, error) {
	return tryAcquire(path, true)
}

// TryAcquireExisting tries to lock path without creating it.
func TryAcquireExisting(path string) (*Lock, error) {
	return tryAcquire(path, false)
}

func tryAcquire(path string, create bool) (*Lock, error) {
	if path == "" {
		return nil, &os.PathError{Op: "lock", Path: path, Err: fs.ErrInvalid}
	}
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		return nil, &os.PathError{Op: "lock", Path: path, Err: errNotRegular}
	}
	if err != nil && (!create || !errors.Is(err, fs.ErrNotExist)) {
		return nil, err
	}

	f, err := openLockFile(path, create)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errNotRegular
	}
	if err == nil {
		err = tryLock(f)
	}
	if err != nil {
		_ = f.Close()
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	return &Lock{file: f}, nil
}

// Release unlocks and closes the file, leaving its path in place.
// Subsequent calls return the same result.
func (l *Lock) Release() error {
	l.once.Do(func() {
		l.err = errors.Join(unlock(l.file), l.file.Close())
	})
	return l.err
}
