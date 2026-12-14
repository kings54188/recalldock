package opsstore

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestB3_02_RejectSQLiteSymlinks(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		t.Run("db"+suffix, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "operations.db")
			if suffix != "" {
				s, err := Open(dir, true)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(filepath.Join(dir, "missing"), path+suffix); err != nil {
				t.Skip(err)
			}
			for _, write := range []bool{false, true} {
				s, err := Open(dir, write)
				if s != nil {
					s.Close()
				}
				if err == nil || !strings.Contains(err.Error(), "symlink") {
					t.Errorf("write=%t: want symlink error, got %v", write, err)
				}
			}
		})
	}
}

func TestB3_03_OnlyWritableOpenTightensPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "operations.db")
	first, err := Open(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	modes := map[string]os.FileMode{dir: 0700, path: 0600, path + "-wal": 0600, path + "-shm": 0600}
	for name, mode := range modes {
		if err := os.Chmod(name, mode|0077); err != nil {
			t.Fatal(err)
		}
	}
	for _, write := range []bool{false, true} {
		s, err := Open(dir, write)
		if s != nil {
			defer s.Close()
		}
		if write && err != nil {
			t.Fatal(err)
		}
		if !write && (err == nil || !strings.Contains(err.Error(), "permissions")) {
			t.Errorf("expected read-only permission diagnostic, got %v", err)
		}
		for name, want := range modes {
			if !write {
				want |= 0077
			}
			info, err := os.Lstat(name)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != want {
				t.Errorf("write=%t: %s mode %04o, want %04o", write, name, got, want)
			}
		}
	}
}
