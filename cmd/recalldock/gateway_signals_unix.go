//go:build !windows

package main

import (
	"os"
	"syscall"
)

func gatewayShutdownSignals() []os.Signal {
	return []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}
}
