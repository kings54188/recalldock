//go:build !windows

package guard

import (
	"errors"
	"os"
	"syscall"
)

func configHasOneLink(_ string, info os.FileInfo) (bool, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("guards.json link count unavailable")
	}
	return stat.Nlink == 1, nil
}
