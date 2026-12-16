//go:build windows

package privatefs

import "os"

// Windows access is governed by ACLs. Mode().Perm() does not describe them.
func checkMode(string, os.FileInfo, os.FileMode, bool) error { return nil }
