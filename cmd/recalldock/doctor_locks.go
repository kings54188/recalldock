package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"recalldock.local/recalldock/internal/filelock"
	"recalldock.local/recalldock/internal/obsidian"
)

const doctorLocksUsage = "doctor locks [--registry ABS_PATH] [--root ABS_PATH] [--vault ABS_PATH]"

func runDoctorLocks(args []string, out io.Writer) error {
	options, err := parseCLIOptions(args, []string{"--registry", "--root", "--vault"}, nil)
	if err != nil {
		return err
	}
	registry, err := gatewayRegistryPath(options.Values["--registry"])
	if err != nil {
		return err
	}
	root, vault := options.Values["--root"], options.Values["--vault"]
	if root == "" {
		root, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("--root must be an absolute path, got %q", root)
	}
	if vault != "" && !filepath.IsAbs(vault) {
		return fmt.Errorf("--vault must be an absolute path, got %q", vault)
	}

	projectPaths, scanErr := doctorProjectLockPaths(root)
	paths := append([]string{registry + ".lock"}, projectPaths...)
	if vault != "" {
		path, err := doctorVaultLockPath(vault)
		if err != nil {
			scanErr = errors.Join(scanErr, err)
		} else {
			paths = append(paths, path)
		}
	}
	if scanErr != nil {
		fmt.Fprintf(out, "[unverified] %q\n", scanErr.Error())
	}

	found, blocked := false, scanErr != nil
	for _, path := range paths {
		lock, err := filelock.TryAcquireExisting(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		found = true
		if err == nil {
			err = lock.Release()
		}
		switch {
		case err == nil:
			fmt.Fprintf(out, "[idle] %q (no advisory holder at check time)\n", path)
		case errors.Is(err, filelock.ErrUnavailable):
			fmt.Fprintf(out, "[held] %q (an advisory lock is active)\n", path)
			blocked = true
		default:
			fmt.Fprintf(out, "[unverified] %q (%q)\n", path, err.Error())
			blocked = true
		}
	}
	if !found && scanErr == nil {
		fmt.Fprintln(out, "No lock files found in the selected paths.")
	}
	fmt.Fprintln(out, "Before switching versions, stop all RecallDock processes and check the process list and host launchers for legacy writers.")
	fmt.Fprintln(out, "An idle advisory lock check cannot detect a legacy O_EXCL writer. See docs/ADVISORY-LOCKS.md.")
	if blocked {
		return errors.New("one or more advisory locks are held or could not be verified")
	}
	return nil
}

func doctorProjectLockPaths(root string) ([]string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	if err := requireLockDoctorDirectory(root); err != nil {
		return nil, err
	}
	metadata := filepath.Join(root, ".recalldock")
	if exists, err := doctorLockMetadataDir(metadata); !exists {
		return nil, err
	}
	paths := []string{filepath.Join(metadata, ".binding.lock")}
	work := filepath.Join(metadata, "work")
	if exists, err := doctorLockMetadataDir(work); !exists {
		return paths, err
	}
	lanes, err := os.ReadDir(work)
	if err != nil {
		return paths, err
	}
	for _, lane := range lanes {
		if lane.IsDir() {
			paths = append(paths, filepath.Join(work, lane.Name(), ".checkpoint.lock"))
		}
	}
	return paths, nil
}

func doctorVaultLockPath(vault string) (string, error) {
	if err := requireLockDoctorDirectory(vault); err != nil {
		return "", err
	}
	return obsidian.ExportLockPath(vault)
}

func requireLockDoctorDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("expected a directory at %q", path)
	}
	return nil
}

func doctorLockMetadataDir(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("unsafe lock metadata directory %q", path)
	}
	return true, nil
}
