//go:build linux

package main

import (
	"fmt"
	"os"
)

func parentProcessCWD() (string, error) {
	return os.Readlink(fmt.Sprintf("/proc/%d/cwd", os.Getppid()))
}
