package privacy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	DefaultWarnCooldownTTL = 10 * time.Minute
	MaxWarnEntriesPerScope = 128
)

type warnCooldownFile struct {
	UpdatedAtUnix int64            `json:"updated_at_unix"`
	SeenUnix      map[string]int64 `json:"seen_unix"`
}

// WarnDeduplicator enforces per-(session, rule_id, target_path) deduplication
// and cooldown for Privacy `warn` mode so repeated reads/edits on the same file
// never flood model context with dozens of duplicate warnings, and NEVER stores
// any matched secret/PII plaintext on disk or in memory.
type WarnDeduplicator struct {
	mu      sync.Mutex
	ttl     time.Duration
	dataDir string
	mem     map[string]map[string]int64 // scopeHash -> dedupKeyHash -> unixSec
}

func NewWarnDeduplicator(dataDir string, ttl time.Duration) *WarnDeduplicator {
	if ttl <= 0 {
		ttl = DefaultWarnCooldownTTL
	}
	return &WarnDeduplicator{
		ttl:     ttl,
		dataDir: strings.TrimSpace(dataDir),
		mem:     make(map[string]map[string]int64),
	}
}

// FilterUnseenRules returns only ruleIDs that have NOT been warned about for
// (sessionScope, targetPath) within the cooldown window.
func (d *WarnDeduplicator) FilterUnseenRules(sessionScope, targetPath string, ruleIDs []string) []string {
	if len(ruleIDs) == 0 {
		return nil
	}
	normTarget := strings.ToLower(strings.ReplaceAll(filepath.ToSlash(strings.TrimSpace(targetPath)), "\\", "/"))
	if normTarget == "" {
		normTarget = "_inline_"
	}
	scopeSum := sha256.Sum256([]byte("warn-scope:" + strings.TrimSpace(sessionScope)))
	scopeKey := hex.EncodeToString(scopeSum[:12])

	now := time.Now().Unix()
	ttlSec := int64(d.ttl.Seconds())
	if ttlSec < 1 {
		ttlSec = 600
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	seen := d.loadScopeLocked(scopeKey, now, ttlSec)
	var novel []string
	changed := false
	for _, r := range ruleIDs {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		kSum := sha256.Sum256([]byte(r + "\x00" + normTarget))
		kh := hex.EncodeToString(kSum[:10])
		if last, ok := seen[kh]; ok && now-last < ttlSec {
			continue
		}
		if len(seen) >= MaxWarnEntriesPerScope {
			// Evict oldest/arbitrary entry to stay strictly bounded
			for oldK := range seen {
				delete(seen, oldK)
				break
			}
		}
		seen[kh] = now
		novel = append(novel, r)
		changed = true
	}
	if changed {
		d.saveScopeLocked(scopeKey, seen, now)
	}
	return novel
}

func (d *WarnDeduplicator) loadScopeLocked(scopeKey string, now, ttlSec int64) map[string]int64 {
	if len(d.mem) > 64 {
		for k := range d.mem {
			delete(d.mem, k)
			break
		}
	}
	m := d.mem[scopeKey]
	if m == nil {
		m = make(map[string]int64)
	}
	if d.dataDir != "" && filepath.IsAbs(d.dataDir) {
		p := filepath.Join(filepath.Clean(d.dataDir), "runtime", "privacy", "warn-"+scopeKey+".json")
		if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= 32*1024 {
			if raw, rerr := os.ReadFile(p); rerr == nil {
				var wf warnCooldownFile
				if json.Unmarshal(raw, &wf) == nil {
					for k, ts := range wf.SeenUnix {
						if now-ts < ttlSec && ts > m[k] {
							m[k] = ts
						}
					}
				}
			}
		}
	}
	for k, ts := range m {
		if now-ts >= ttlSec {
			delete(m, k)
		}
	}
	d.mem[scopeKey] = m
	return m
}

func (d *WarnDeduplicator) saveScopeLocked(scopeKey string, seen map[string]int64, now int64) {
	if d.dataDir == "" || !filepath.IsAbs(d.dataDir) {
		return
	}
	rtParent := filepath.Join(filepath.Clean(d.dataDir), "runtime")
	rtDir := filepath.Join(rtParent, "privacy")
	for _, dir := range []string{rtParent, rtDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
		info, err := os.Lstat(dir)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			_ = os.Chmod(dir, 0o700)
		}
	}

	target := filepath.Join(rtDir, "warn-"+scopeKey+".json")
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return
	}
	body, err := json.Marshal(warnCooldownFile{
		UpdatedAtUnix: now,
		SeenUnix:      seen,
	})
	if err != nil {
		return
	}
	tmp := target + ".tmp"
	tf, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	_, werr := tf.Write(body)
	cerr := tf.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp)
		return
	}
	_ = os.Rename(tmp, target)
	maybeLazySweepWarnDir(rtDir, 24*time.Hour)
}

func maybeLazySweepWarnDir(rtDir string, ttl time.Duration) {
	marker := filepath.Join(rtDir, ".last_gc")
	if info, err := os.Lstat(marker); err == nil && time.Since(info.ModTime()) < 15*time.Minute {
		return
	}
	_ = os.WriteFile(marker, []byte("gc\n"), 0o600)
	_, _ = SweepExpiredWarnFiles(filepath.Dir(filepath.Dir(rtDir)), ttl, false)
}

// SweepExpiredWarnFiles removes expired Privacy warn cooldown files (> ttl).
func SweepExpiredWarnFiles(dataDir string, ttl time.Duration, dryRun bool) (int, error) {
	if strings.TrimSpace(dataDir) == "" || !filepath.IsAbs(dataDir) {
		return 0, nil
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	rtDir := filepath.Join(filepath.Clean(dataDir), "runtime", "privacy")
	entries, err := os.ReadDir(rtDir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-ttl)
	removed := 0
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasPrefix(name, "warn-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		p := filepath.Join(rtDir, name)
		info, err := os.Lstat(p)
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if dryRun {
			removed++
			continue
		}
		if os.Remove(p) == nil {
			removed++
		}
	}
	return removed, nil
}
