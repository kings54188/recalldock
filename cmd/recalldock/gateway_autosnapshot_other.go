//go:build !linux

package main

import "errors"

func parentProcessCWD() (string, error) {
	return "", errors.ErrUnsupported
}
