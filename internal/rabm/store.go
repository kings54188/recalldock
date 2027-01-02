package rabm

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	MaxStateBytes        = 64 * 1024
	DefaultStateTTL      = 24 * time.Hour
	MaxCachedSessionDirs = 128
)

var (
	ErrSymlinkRejected = errors.New("rabm runtime directory or state file must not be a symlink")
	ErrEmptySessionID  = errors.New("rabm requires a non-empty host session ID for persistent state")
)

// SessionKey derives a fixed-length, traversal-proof key from (host, sessionID).
func SessionKey(host, sessionID string) (string, error) {
	h := strings.TrimSpace(host)
	s := strings.TrimSpace(sessionID)
	if h == "" || s == "" {
		return "", ErrEmptySessionID
	}
	sum := sha256.Sum256([]byte(h + "\x00" + s))
	return hex.EncodeToString(sum[:16]), nil
}

func ensureRuntimeDir(dataDir string) (string, error) {
	if strings.TrimSpace(dataDir) == "" || !filepath.IsAbs(dataDir) {
		return "", errors.New("rabm requires an absolute dataDir")
	}
	rtParent := filepath.Join(filepath.Clean(dataDir), "runtime")
	if err := mkdirSecure0700(rtParent); err != nil {
		return "", err
	}
	rtDir := filepath.Join(rtParent, "rabm")
	if err := mkdirSecure0700(rtDir); err != nil {
		return "", err
	}
	return rtDir, nil
}

func mkdirSecure0700(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return ErrSymlinkRejected
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// UpdateSession serializes concurrent updates to the same (host, sessionID)
// using an OS advisory lock on a stable `.lock` inode (never unlinked on unlock),
// recovers cleanly from corrupt/truncated JSON, and atomically commits via `.tmp` + rename.
func UpdateSession(dataDir, host, sessionID string, fn func(st *SessionState) error) error {
	key, err := SessionKey(host, sessionID)
	if err != nil {
		return err
	}
	rtDir, err := ensureRuntimeDir(dataDir)
	if err != nil {
		return err
	}

	lockPath := filepath.Join(rtDir, "session-"+key+".lock")
	var lf *os.File
	for attempt := 0; attempt < 3; attempt++ {
		if info, lerr := os.Lstat(lockPath); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			return ErrSymlinkRejected
		}
		f, openErr := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if openErr != nil {
			return openErr
		}
		if err := lockFileExclusive(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("lock session state: %w", err)
		}
		fdInfo, statErr := f.Stat()
		pathInfo, lstatErr := os.Lstat(lockPath)
		if statErr == nil && lstatErr == nil && os.SameFile(fdInfo, pathInfo) {
			lf = f
			break
		}
		_ = unlockFile(f)
		_ = f.Close()
	}
	if lf == nil {
		return errors.New("lock session state: lock file inode changed")
	}
	defer lf.Close()
	defer func() {
		_ = unlockFile(lf)
	}()

	statePath := filepath.Join(rtDir, "session-"+key+".json")
	st, recovered := readSessionRecovering(statePath, host, sessionID)
	if recovered {
		st.CorruptRecoveries++
	}

	if err := fn(st); err != nil {
		return err
	}
	st.UpdatedAtUnix = time.Now().Unix()

	body, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if len(body) > MaxStateBytes {
		return errors.New("serialized rabm session state exceeds MaxStateBytes")
	}

	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := fmt.Sprintf("%s.tmp.%d.%s", statePath, os.Getpid(), hex.EncodeToString(rnd[:]))
	tf, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := tf.Write(body)
	serr := tf.Sync()
	cerr := tf.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmpPath)
		return errors.Join(werr, serr, cerr)
	}
	if err := atomicRenameWithRetry(tmpPath, statePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	maybeLazySweepRuntimeDir(dataDir, rtDir)
	return nil
}

func atomicRenameWithRetry(src, dst string) error {
	var lastErr error
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 4
	}
	for i := 0; i < attempts; i++ {
		if err := os.Rename(src, dst); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if i+1 < attempts {
			time.Sleep(5 * time.Millisecond)
		}
	}
	return lastErr
}

// maybeLazySweepRuntimeDir runs a bounded, non-blocking lazy GC on write (at
// most once per 10 minutes, zero background goroutines) to evict expired or
// excess inactive session files.
func maybeLazySweepRuntimeDir(dataDir, rtDir string) {
	marker := filepath.Join(rtDir, ".last_gc")
	if info, err := os.Lstat(marker); err == nil && time.Since(info.ModTime()) < 10*time.Minute {
		return
	}
	_ = os.WriteFile(marker, []byte("gc\n"), 0o600)
	_, _ = SweepExpiredWithCap(dataDir, DefaultStateTTL, MaxCachedSessionDirs, false)
}

func readSessionRecovering(statePath, host, sessionID string) (*SessionState, bool) {
	info, err := os.Lstat(statePath)
	if err != nil {
		return NewSessionState(host, sessionID), false
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > MaxStateBytes {
		return NewSessionState(host, sessionID), true
	}
	f, err := os.Open(statePath)
	if err != nil {
		return NewSessionState(host, sessionID), true
	}
	raw, rerr := io.ReadAll(io.LimitReader(f, MaxStateBytes+1))
	_ = f.Close()
	if rerr != nil || len(raw) == 0 || len(raw) > MaxStateBytes {
		return NewSessionState(host, sessionID), true
	}
	var st SessionState
	if err := json.Unmarshal(raw, &st); err != nil || st.SessionID != sessionID || st.Host != host {
		return NewSessionState(host, sessionID), true
	}
	st.ensureMaps()
	return &st, false
}

// SweepExpired removes session state and lock files older than ttl, acquiring a
// non-blocking exclusive lock first so an active session is never unlinked mid-flight.
func SweepExpired(dataDir string, ttl time.Duration) (int, error) {
	return SweepExpiredWithCap(dataDir, ttl, 0, false)
}

func SweepExpiredWithCap(dataDir string, ttl time.Duration, maxKeep int, dryRun bool) (int, error) {
	if ttl <= 0 {
		ttl = DefaultStateTTL
	}
	rtDir := filepath.Join(filepath.Clean(dataDir), "runtime", "rabm")
	entries, err := os.ReadDir(rtDir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-ttl)
	removed := 0
	type sessEntry struct {
		key   string
		path  string
		mtime time.Time
	}
	var kept []sessEntry

	tryEvict := func(key, statePath string, mustBefore time.Time) bool {
		if dryRun {
			return true
		}
		lockPath := filepath.Join(rtDir, "session-"+key+".lock")
		lf, lerr := os.OpenFile(lockPath, os.O_RDWR, 0o600)
		if lerr == nil {
			acquired, _ := tryLockFileExclusive(lf)
			if !acquired {
				_ = lf.Close()
				return false
			}
			evicted := false
			if info2, err2 := os.Lstat(statePath); err2 == nil && (mustBefore.IsZero() || info2.ModTime().Before(mustBefore)) {
				if os.Remove(statePath) == nil {
					evicted = true
				}
			}
			_ = unlockFile(lf)
			_ = lf.Close()
			return evicted
		} else if os.IsNotExist(lerr) {
			return os.Remove(statePath) == nil
		}
		return false
	}

	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasPrefix(name, "session-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		statePath := filepath.Join(rtDir, name)
		info, err := os.Lstat(statePath)
		if err != nil {
			continue
		}
		key := strings.TrimSuffix(strings.TrimPrefix(name, "session-"), ".json")
		if info.ModTime().Before(cutoff) {
			if tryEvict(key, statePath, cutoff) {
				removed++
				continue
			}
		}
		kept = append(kept, sessEntry{key: key, path: statePath, mtime: info.ModTime()})
	}

	if maxKeep > 0 && len(kept) > maxKeep {
		sort.Slice(kept, func(i, j int) bool { return kept[i].mtime.Before(kept[j].mtime) })
		needEvict := len(kept) - maxKeep
		for i := 0; i < len(kept) && needEvict > 0; i++ {
			if tryEvict(kept[i].key, kept[i].path, time.Time{}) {
				removed++
				needEvict--
			}
		}
	}
	return removed, nil
}
