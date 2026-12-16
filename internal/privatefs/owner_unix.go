//go:build !windows

package privatefs

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func checkMode(path string, info os.FileInfo, want os.FileMode, write bool) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("cannot verify current user owns %q", path)
	}
	if !info.IsDir() && st.Nlink > 1 {
		return fmt.Errorf("SQLite file %q has multiple hard links", path)
	}
	if info.Mode().Perm()&0077 == 0 {
		return nil
	}
	if !write || info.Mode()&os.ModeSticky != 0 || path == "/" {
		return fmt.Errorf("unsafe permissions %04o on %q: set %04o on the real path", info.Mode().Perm(), path, want)
	}
	// Check the opened inode again and chmod only that descriptor.
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("cannot tighten permissions on %q: %w", path, err)
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) || current.Sys().(*syscall.Stat_t).Uid != st.Uid || (!current.IsDir() && current.Sys().(*syscall.Stat_t).Nlink != 1) {
		return fmt.Errorf("unsafe file change while checking permissions on %q", path)
	}
	if err := f.Chmod(want); err != nil {
		return fmt.Errorf("cannot tighten permissions on %q: %w", path, err)
	}
	current, err = f.Stat()
	if err != nil {
		return err
	}
	if current.Mode().Perm() != want {
		return fmt.Errorf("failed to set private permissions %04o on %q", want, path)
	}
	return nil
}
