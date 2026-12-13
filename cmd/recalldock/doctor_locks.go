package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"recalldock.local/recalldock/internal/filelock"
	"recalldock.local/recalldock/internal/obsidian"
	"recalldock.local/recalldock/internal/project"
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
	explicitRoot := options.Values["--root"] != ""
	root, vault := options.Values["--root"], options.Values["--vault"]
	if !explicitRoot {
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

	projectPaths, scanErr := doctorProjectLockPaths(root, !explicitRoot)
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

func doctorProjectLockPaths(root string, walkUp bool) ([]string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	if err := requireLockDoctorDirectory(root); err != nil {
		return nil, err
	}
	metadata, exists, err := resolveDoctorProjectMetadataDir(root, walkUp)
	if !exists {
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

// resolveDoctorProjectMetadataDir locates the project's `.recalldock` metadata
// directory. Explicit `--root` checks only that directory; omitted `--root`
// walks upward from cwd to the nearest enclosing `.recalldock` directory while
// stopping before `$HOME`, filesystem root, or an enclosing git repo boundary.
func resolveDoctorProjectMetadataDir(start string, walkUp bool) (string, bool, error) {
	if !walkUp {
		metadata := filepath.Join(start, ".recalldock")
		exists, err := doctorLockMetadataDir(metadata)
		return metadata, exists, err
	}
	stop := project.EnclosingRepositoryRoot(start)
	home := doctorLockHomeDir()
	current := filepath.Clean(start)
	for depth := 0; depth < 64; depth++ {
		if (home != "" && sameLockDoctorPath(current, home)) || filepath.Dir(current) == current {
			return "", false, nil
		}
		metadata := filepath.Join(current, ".recalldock")
		exists, err := doctorLockMetadataDir(metadata)
		if exists || err != nil {
			return metadata, exists, err
		}
		if stop == "" {
			if _, err := os.Lstat(filepath.Join(current, ".git")); err == nil {
				return "", false, nil
			}
		}
		if stop != "" && sameLockDoctorPath(current, stop) {
			if linked, mainRoot := project.IsLinkedWorktree(current); linked && mainRoot != "" {
				mainMeta := filepath.Join(mainRoot, ".recalldock")
				mainExists, mainErr := doctorLockMetadataDir(mainMeta)
				if mainExists || mainErr != nil {
					return mainMeta, mainExists, mainErr
				}
			}
			return "", false, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", false, nil
		}
		current = parent
	}
	return "", false, nil
}

func doctorLockHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(home)
}

func sameLockDoctorPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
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
