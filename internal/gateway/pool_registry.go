package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"recalldock.local/recalldock/internal/filelock"
)

func canonicalPath(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return cleanRootPath(path)
}

func cleanRootPath(path string) string {
	cleaned := filepath.Clean(path)
	if runtime.GOOS == "windows" && len(cleaned) >= 2 && cleaned[1] == ':' && cleaned[0] >= 'a' && cleaned[0] <= 'z' {
		cleaned = strings.ToUpper(cleaned[:1]) + cleaned[1:]
	}
	return cleaned
}

func localAbsoluteRoot(path string) bool {
	return filepath.IsAbs(path) && (runtime.GOOS != "windows" || !strings.HasPrefix(filepath.Clean(path), `\\`))
}

func (p *Pool) registry() (Registry, error) { return ReadRegistry(p.RegistryPath) }

func writeRegistry(path string, reg Registry) error {
	if !filepath.IsAbs(path) {
		return errors.New("registry path must be absolute")
	}
	body, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".gateway-*.json")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(body); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (p *Pool) Update(fn func(*Registry) error) error {
	lock, err := filelock.TryAcquire(p.RegistryPath + ".lock")
	if err != nil {
		return fmt.Errorf("registry lock unavailable: %w", err)
	}
	defer lock.Release()
	reg, err := p.registry()
	if err != nil {
		return err
	}
	if reg.Servers == nil {
		reg.Servers = map[string]Server{}
	}
	if err := fn(&reg); err != nil {
		return err
	}
	if err := ValidateRegistry(reg); err != nil {
		return err
	}
	return writeRegistry(p.RegistryPath, reg)
}
