package continuity

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	frameMagic             = [4]byte{'R', 'C', 'W', '1'}
	castagnoliTb           = crc32.MakeTable(crc32.Castagnoli)
	ErrWALMiddleCorruption = errors.New("continuity WAL has corruption before a later valid frame")
)

const (
	maxFrameBytes          = 32 * 1024
	defaultAutoCompactTail = 64
	DefaultStreamTTL       = 7 * 24 * time.Hour
	MaxResolvedStreams     = 128
)

// TestCrashHook allows deterministic fault/crash injection in tests (e.g.
// mid-snapshot replacement before os.Rename) without affecting production builds.
type CrashPoint string

const (
	CrashBeforeSnapshotRename CrashPoint = "before_snapshot_rename"
	CrashAfterSnapshotRename  CrashPoint = "after_snapshot_rename_before_wal_trim"
)

type streamMemCache struct {
	walInfo   os.FileInfo
	walSize   int64
	walMtime  int64
	snapMtime int64
	maxSeq    uint64
	tailLen   int
	recentIDs map[string]Record
}

type FramedWALStore struct {
	baseDir         string
	autoCompactTail int
	mu              sync.Mutex
	readCoalesced   map[string]int
	cache           map[string]*streamMemCache
	OnCrashPoint    func(CrashPoint)
}

func NewFramedWALStore(dataDir string, autoCompactTail int) (*FramedWALStore, error) {
	if strings.TrimSpace(dataDir) == "" || !filepath.IsAbs(dataDir) {
		return nil, errors.New("continuity requires an absolute dataDir")
	}
	if autoCompactTail <= 0 {
		autoCompactTail = defaultAutoCompactTail
	}
	return &FramedWALStore{
		baseDir:         filepath.Join(filepath.Clean(dataDir), "runtime", "continuity"),
		autoCompactTail: autoCompactTail,
		readCoalesced:   make(map[string]int),
		cache:           make(map[string]*streamMemCache),
	}, nil
}

func (s *FramedWALStore) Close() error { return nil }

func (s *FramedWALStore) ensureStreamDir(key string) (string, error) {
	dir := filepath.Join(s.baseDir, key)
	return dir, ensurePrivateDirs(filepath.Dir(s.baseDir), s.baseDir, dir)
}

func ensurePrivateDirs(dirs ...string) error {
	for _, dir := range dirs {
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
	}
	return nil
}

func encodeFrame(rec Record) ([]byte, error) {
	payload, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	if len(payload) == 0 || len(payload) > maxFrameBytes {
		return nil, errors.New("continuity record exceeds frame limit")
	}
	buf := make([]byte, 12+len(payload))
	copy(buf[0:4], frameMagic[:])
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(payload)))
	binary.LittleEndian.PutUint32(buf[8:12], crc32.Checksum(payload, castagnoliTb))
	copy(buf[12:], payload)
	return buf, nil
}

func readWALFrames(walPath string) (records []Record, validOffset int64, warnings []DiagnosticWarning, err error) {
	info, statErr := os.Lstat(walPath)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil, 0, nil, nil
	}
	if statErr != nil {
		return nil, 0, nil, statErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, 0, nil, ErrSymlinkRejected
	}
	raw, err := os.ReadFile(walPath)
	if err != nil {
		return nil, 0, nil, err
	}

	offset := 0
	total := len(raw)
	for offset < total {
		if total-offset < 12 {
			warnings = append(warnings, DiagnosticWarning{
				Code:    "TAIL_TRUNCATED",
				Message: fmt.Sprintf("truncated WAL header at byte offset %d (%d trailing bytes ignored)", offset, total-offset),
			})
			break
		}
		if raw[offset] != frameMagic[0] || raw[offset+1] != frameMagic[1] || raw[offset+2] != frameMagic[2] || raw[offset+3] != frameMagic[3] {
			warnings = append(warnings, DiagnosticWarning{
				Code:    "TAIL_CRC_MISMATCH",
				Message: fmt.Sprintf("invalid WAL frame magic at byte offset %d", offset),
			})
			break
		}
		pLen := int(binary.LittleEndian.Uint32(raw[offset+4 : offset+8]))
		wantCRC := binary.LittleEndian.Uint32(raw[offset+8 : offset+12])
		if pLen <= 0 || pLen > maxFrameBytes {
			warnings = append(warnings, DiagnosticWarning{
				Code:    "TAIL_CRC_MISMATCH",
				Message: fmt.Sprintf("invalid WAL frame length %d at offset %d", pLen, offset),
			})
			break
		}
		if total-offset-12 < pLen {
			warnings = append(warnings, DiagnosticWarning{
				Code:    "TAIL_TRUNCATED",
				Message: fmt.Sprintf("truncated WAL frame payload at offset %d (have %d want %d)", offset, total-offset-12, pLen),
			})
			break
		}
		payload := raw[offset+12 : offset+12+pLen]
		gotCRC := crc32.Checksum(payload, castagnoliTb)
		if gotCRC != wantCRC {
			warnings = append(warnings, DiagnosticWarning{
				Code:    "TAIL_CRC_MISMATCH",
				Message: fmt.Sprintf("WAL frame CRC32C mismatch at offset %d", offset),
			})
			break
		}
		var rec Record
		if err := json.Unmarshal(payload, &rec); err != nil {
			warnings = append(warnings, DiagnosticWarning{
				Code:    "TAIL_CRC_MISMATCH",
				Message: fmt.Sprintf("corrupt WAL JSON payload at offset %d", offset),
			})
			break
		}
		if rec.SchemaVersion != SchemaVersion {
			return nil, int64(offset), warnings, fmt.Errorf("%w: got %d", ErrSchemaUnsupported, rec.SchemaVersion)
		}
		records = append(records, rec)
		offset += 12 + pLen
	}
	if offset < total && hasValidWALFrameAfter(raw, offset+1) {
		return records, int64(offset), []DiagnosticWarning{{
			Code:    "MIDSTREAM_CORRUPTION",
			Message: fmt.Sprintf("invalid WAL frame before a later valid frame at byte offset %d", offset),
		}}, fmt.Errorf("%w at byte offset %d", ErrWALMiddleCorruption, offset)
	}
	return records, int64(offset), warnings, nil
}

func hasValidWALFrameAfter(raw []byte, start int) bool {
	for start+12 <= len(raw) {
		match := bytes.Index(raw[start:], frameMagic[:])
		if match < 0 {
			return false
		}
		offset := start + match
		start = offset + 1
		if offset+12 > len(raw) {
			return false
		}
		size := int(binary.LittleEndian.Uint32(raw[offset+4 : offset+8]))
		if size <= 0 || size > maxFrameBytes || size > len(raw)-offset-12 {
			continue
		}
		body := raw[offset+12 : offset+12+size]
		if crc32.Checksum(body, castagnoliTb) == binary.LittleEndian.Uint32(raw[offset+8:offset+12]) && json.Valid(body) {
			return true
		}
	}
	return false
}

func readSnapshotFile(snapPath, root, lane string) (Snapshot, bool, error) {
	empty := Snapshot{
		SchemaVersion: SchemaVersion,
		PolicyVersion: PolicyVersion,
		Root:          root,
		Lane:          lane,
		Operations:    make(map[string]Record),
	}
	info, err := os.Lstat(snapPath)
	if errors.Is(err, os.ErrNotExist) {
		return empty, false, nil
	}
	if err != nil {
		return empty, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return empty, false, ErrSymlinkRejected
	}
	raw, err := os.ReadFile(snapPath)
	if err != nil {
		return empty, false, err
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return empty, false, err
	}
	if snap.SchemaVersion != SchemaVersion {
		return empty, false, fmt.Errorf("%w: snapshot version %d", ErrSchemaUnsupported, snap.SchemaVersion)
	}
	if snap.Operations == nil {
		snap.Operations = make(map[string]Record)
	}
	return snap, true, nil
}

func applyRecordToSnapshot(snap *Snapshot, rec Record) (replayed bool) {
	if rec.Seq <= snap.CoveredSeq {
		return true
	}
	if existing, ok := snap.Operations[rec.OpID]; ok {
		if existing.AttemptID == rec.AttemptID && existing.State == rec.State && existing.EvidenceRef == rec.EvidenceRef && existing.TargetPostSHA256 == rec.TargetPostSHA256 {
			if rec.Seq > snap.CoveredSeq {
				snap.CoveredSeq = rec.Seq
			}
			return true
		}
	}
	snap.CoveredSeq = rec.Seq
	if rec.SemanticGeneration > snap.LastSemanticGeneration {
		snap.LastSemanticGeneration = rec.SemanticGeneration
	}
	snap.CoalescedReadTotal += rec.CoalescedReads
	if rec.Kind != KindReadOnly {
		if _, exists := snap.Operations[rec.OpID]; !exists {
			snap.OpOrder = append(snap.OpOrder, rec.OpID)
		}
		// Preserve pre-SHA256 from PREPARED if subsequent state transitions omit it
		if prev, exists := snap.Operations[rec.OpID]; exists && rec.TargetPreSHA256 == "" {
			rec.TargetPreSHA256 = prev.TargetPreSHA256
			if rec.TargetRef == "" {
				rec.TargetRef = prev.TargetRef
			}
		}
		snap.Operations[rec.OpID] = rec
		// Evict oldest RESOLVED operations when exceeding MaxActiveOpsInSnapshot,
		// NEVER evicting unconfirmed PREPARED/DISPATCHED operations!
		for len(snap.OpOrder) > MaxActiveOpsInSnapshot {
			evicted := false
			for idx, id := range snap.OpOrder {
				op := snap.Operations[id]
				if op.State == StateVerified || op.State == StateFailed {
					delete(snap.Operations, id)
					snap.OpOrder = append(snap.OpOrder[:idx], snap.OpOrder[idx+1:]...)
					evicted = true
					break
				}
			}
			if !evicted {
				break
			}
		}
	}
	snap.UpdatedAtUnixNano = rec.TimestampUnixNano
	return false
}

// LockedLane operates on one journal while its stable cross-process lock is held.
type LockedLane struct {
	store           *FramedWALStore
	root, lane, key string
}

// WithLane serializes intent registration, completion and maintenance. Callers
// must acquire the lane before any SQLite write transaction.
func (s *FramedWALStore) WithLane(ctx context.Context, root, lane string, fn func(*LockedLane) error) error {
	root, lane = CanonicalRoot(root), strings.TrimSpace(lane)
	key := streamKey(root, lane)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	lock, err := lockStream(ctx, s.baseDir, key)
	if err != nil {
		return err
	}
	defer releaseVerifiedLock(lock)
	return fn(&LockedLane{store: s, root: root, lane: lane, key: key})
}

func waitFileLock(ctx context.Context) error {
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// A fixed set of 4096 stable lock paths bounds maintenance overhead and
// avoids replacing lock inodes. Hash collisions serialize only local work.
func lockStream(ctx context.Context, base, key string) (*os.File, error) {
	dir := filepath.Join(base, "locks")
	if err := ensurePrivateDirs(filepath.Dir(base), base, dir); err != nil {
		return nil, err
	}
	return acquireVerifiedLock(ctx, filepath.Join(dir, key[:3]+".lock"))
}

func (s *FramedWALStore) RecordEvent(scope Scope, rec Record, requireDurable bool) (Record, error) {
	if !scope.ExplicitEnrolled || strings.TrimSpace(scope.Root) == "" || strings.TrimSpace(scope.Lane) == "" {
		return Record{}, ErrNotEnrolled
	}
	var out Record
	err := s.WithLane(context.Background(), scope.Root, scope.Lane, func(l *LockedLane) error {
		var err error
		out, err = l.RecordEvent(scope, rec, requireDurable)
		return err
	})
	if err != nil && requireDurable && !errors.Is(err, ErrNotEnrolled) && !errors.Is(err, ErrDurabilityRequired) {
		err = fmt.Errorf("%w: %w", ErrDurabilityRequired, err)
	}
	if err == nil && rec.Kind != KindReadOnly {
		s.maybeLazySweepStreams()
	}
	return out, err
}

func (l *LockedLane) RecordEvent(scope Scope, rec Record, requireDurable bool) (Record, error) {
	s := l.store
	if strings.TrimSpace(scope.Root) == "" || strings.TrimSpace(scope.Lane) == "" || !scope.ExplicitEnrolled {
		return Record{}, ErrNotEnrolled
	}
	screened, err := ScreenTargetRef(rec.TargetRef, nil)
	if err != nil {
		return Record{}, err
	}
	rec.TargetRef = screened
	rec.SchemaVersion = SchemaVersion
	rec.PolicyVersion = PolicyVersion
	rec.Host = scope.Host
	rec.SessionID = scope.SessionID
	rec.Root, rec.Lane = l.root, l.lane
	if streamKey(scope.Root, scope.Lane) != l.key {
		return Record{}, ErrNotEnrolled
	}
	if rec.TimestampUnixNano == 0 {
		rec.TimestampUnixNano = time.Now().UnixNano()
	}

	key := l.key

	// Non-critical read-only statistics can be coalesced in memory and flushed
	// piggybacked on the next substantive record or explicit Compact, never losing
	// side-effect intents while avoiding disk churn on pure read bursts.
	if rec.Kind == KindReadOnly && !requireDurable {
		s.mu.Lock()
		s.readCoalesced[key]++
		cnt := s.readCoalesced[key]
		s.mu.Unlock()
		if cnt < 16 {
			return rec, nil
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	failWrap := func(cause error) error {
		if requireDurable {
			return fmt.Errorf("%w: %w", ErrDurabilityRequired, cause)
		}
		return cause
	}

	dir, err := s.ensureStreamDir(key)
	if err != nil {
		return Record{}, failWrap(err)
	}

	snapPath := filepath.Join(dir, "snapshot.json")
	walPath := filepath.Join(dir, "wal.log")

	idemKey := func(opID, attID string, st OpState) string {
		return opID + "\x00" + attID + "\x00" + string(st)
	}

	var maxSeq uint64
	var tailCount int
	var validOff int64
	var warnings []DiagnosticWarning

	wInfo, wErr := os.Lstat(walPath)
	sInfo, sErr := os.Lstat(snapPath)
	if wErr == nil && (wInfo.Mode()&os.ModeSymlink != 0 || !wInfo.Mode().IsRegular()) {
		return Record{}, failWrap(ErrSymlinkRejected)
	}
	if sErr == nil && (sInfo.Mode()&os.ModeSymlink != 0 || !sInfo.Mode().IsRegular()) {
		return Record{}, failWrap(ErrSymlinkRejected)
	}
	var wSize, wMtime, sMtime int64
	if wErr == nil {
		wSize, wMtime = wInfo.Size(), wInfo.ModTime().UnixNano()
	}
	if sErr == nil {
		sMtime = sInfo.ModTime().UnixNano()
	}

	mc := s.cache[key]
	if mc != nil && wInfo != nil && mc.walInfo != nil && os.SameFile(mc.walInfo, wInfo) && mc.walSize == wSize && mc.walMtime == wMtime && mc.snapMtime == sMtime {
		if rec.OpID != "" {
			if prev, ok := mc.recentIDs[idemKey(rec.OpID, rec.AttemptID, rec.State)]; ok {
				return prev, nil
			}
		}
		maxSeq = mc.maxSeq
		tailCount = mc.tailLen
		validOff = wSize
	} else {
		snap, _, err := readSnapshotFile(snapPath, rec.Root, rec.Lane)
		if err != nil {
			return Record{}, failWrap(err)
		}
		var tail []Record
		tail, validOff, warnings, err = readWALFrames(walPath)
		if err != nil {
			return Record{}, failWrap(err)
		}
		recent := make(map[string]Record, len(snap.Operations)+len(tail)+4)
		for _, op := range snap.Operations {
			if op.OpID != "" {
				recent[idemKey(op.OpID, op.AttemptID, op.State)] = op
			}
		}
		maxSeq = snap.CoveredSeq
		for _, t := range tail {
			if t.Seq > maxSeq {
				maxSeq = t.Seq
			}
			if t.OpID != "" {
				recent[idemKey(t.OpID, t.AttemptID, t.State)] = t
			}
		}
		if rec.OpID != "" {
			if prev, ok := recent[idemKey(rec.OpID, rec.AttemptID, rec.State)]; ok {
				return prev, nil
			}
		}
		tailCount = len(tail)
		mc = &streamMemCache{recentIDs: recent}
		s.cache[key] = mc
	}

	if rec.Seq == 0 {
		rec.Seq = maxSeq + 1
	}
	if rec.Seq > maxSeq {
		maxSeq = rec.Seq
	}
	rec.CoalescedReads += s.readCoalesced[key]
	delete(s.readCoalesced, key)

	frame, err := encodeFrame(rec)
	if err != nil {
		return Record{}, failWrap(err)
	}

	createdWAL := errors.Is(wErr, os.ErrNotExist)
	wf, err := os.OpenFile(walPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		delete(s.cache, key)
		return Record{}, failWrap(err)
	}
	// If a previous crash left torn tail bytes, repair-truncate to validOff before appending
	if len(warnings) > 0 {
		if err := wf.Truncate(validOff); err != nil {
			_ = wf.Close()
			delete(s.cache, key)
			return Record{}, failWrap(err)
		}
	}
	if _, err := wf.Seek(0, io.SeekEnd); err != nil {
		_ = wf.Close()
		delete(s.cache, key)
		return Record{}, failWrap(err)
	}
	n, werr := wf.Write(frame)
	if werr == nil && n != len(frame) {
		werr = io.ErrShortWrite
	}
	var serr error
	if werr == nil && requireDurable {
		serr = wf.Sync()
	}
	postInfo, statAfterErr := wf.Stat()
	cerr := wf.Close()
	if werr != nil || serr != nil || cerr != nil {
		delete(s.cache, key)
		return Record{}, failWrap(errors.Join(werr, serr, cerr))
	}
	if createdWAL && requireDurable {
		if err := syncDir(dir); err != nil {
			delete(s.cache, key)
			return Record{}, failWrap(err)
		}
	}

	if statAfterErr == nil && mc != nil {
		mc.walInfo = postInfo
		mc.walSize = postInfo.Size()
		mc.walMtime = postInfo.ModTime().UnixNano()
		mc.snapMtime = sMtime
		mc.maxSeq = maxSeq
		mc.tailLen = tailCount + 1
		if rec.OpID != "" {
			mc.recentIDs[idemKey(rec.OpID, rec.AttemptID, rec.State)] = rec
		}
	} else {
		delete(s.cache, key)
	}

	if tailCount+1 >= s.autoCompactTail {
		_, _ = s.compactLocked(dir, rec.Root, rec.Lane)
		delete(s.cache, key)
	}

	return rec, nil
}

func (s *FramedWALStore) Compact(scope Scope) (Snapshot, error) {
	var snap Snapshot
	err := s.WithLane(context.Background(), scope.Root, scope.Lane, func(l *LockedLane) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		dir, err := s.ensureStreamDir(l.key)
		if err != nil {
			return err
		}
		delete(s.cache, l.key)
		snap, err = s.compactLocked(dir, l.root, l.lane)
		return err
	})
	return snap, err
}

func (s *FramedWALStore) compactLocked(dir, root, lane string) (Snapshot, error) {
	snapPath := filepath.Join(dir, "snapshot.json")
	walPath := filepath.Join(dir, "wal.log")

	snap, _, err := readSnapshotFile(snapPath, root, lane)
	if err != nil {
		return Snapshot{}, err
	}
	tail, _, _, err := readWALFrames(walPath)
	if err != nil {
		return Snapshot{}, err
	}
	key := streamKey(root, lane)
	if pendingReads := s.readCoalesced[key]; pendingReads > 0 {
		snap.CoalescedReadTotal += pendingReads
		delete(s.readCoalesced, key)
	}
	for _, rec := range tail {
		applyRecordToSnapshot(&snap, rec)
	}
	if snap.UpdatedAtUnixNano == 0 {
		snap.UpdatedAtUnixNano = time.Now().UnixNano()
	}

	// Step 1: Write durable snapshot temp file + fsync + atomic rename + dir fsync
	if err := writeAtomicSyncedFile(dir, snapPath, snap, func() {
		if s.OnCrashPoint != nil {
			s.OnCrashPoint(CrashBeforeSnapshotRename)
		}
	}); err != nil {
		return Snapshot{}, err
	}

	if s.OnCrashPoint != nil {
		s.OnCrashPoint(CrashAfterSnapshotRename)
	}

	// Step 2: ONLY AFTER snapshot + dir fsync succeed, rewrite WAL keeping ONLY
	// records strictly > snap.CoveredSeq (zero loss if crash happens mid-step!).
	var keepFrames []byte
	for _, rec := range tail {
		if rec.Seq > snap.CoveredSeq {
			f, ferr := encodeFrame(rec)
			if ferr != nil {
				return snap, ferr
			}
			keepFrames = append(keepFrames, f...)
		}
	}
	if err := writeAtomicRawSyncedFile(dir, walPath, keepFrames); err != nil {
		return snap, err
	}
	return snap, nil
}

func writeAtomicSyncedFile(dir, targetPath string, val any, preRenameHook func()) error {
	body, err := json.Marshal(val)
	if err != nil {
		return err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := fmt.Sprintf("%s.tmp.%d.%s", targetPath, os.Getpid(), hex.EncodeToString(rnd[:]))
	tf, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	n, werr := tf.Write(body)
	if werr == nil && n != len(body) {
		werr = io.ErrShortWrite
	}
	serr := tf.Sync()
	cerr := tf.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmpPath)
		return errors.Join(werr, serr, cerr)
	}
	if preRenameHook != nil {
		preRenameHook()
	}
	if err := atomicRenameClosed(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return syncDir(dir)
}

func writeAtomicRawSyncedFile(dir, targetPath string, body []byte) error {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmpPath := fmt.Sprintf("%s.tmp.%d.%s", targetPath, os.Getpid(), hex.EncodeToString(rnd[:]))
	tf, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	n, werr := tf.Write(body)
	if werr == nil && n != len(body) {
		werr = io.ErrShortWrite
	}
	serr := tf.Sync()
	cerr := tf.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmpPath)
		return errors.Join(werr, serr, cerr)
	}
	if err := atomicRenameClosed(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return syncDir(dir)
}

// atomicRenameClosed executes os.Rename AFTER all file descriptors are closed,
// retrying briefly on Windows to tolerate transient NTFS indexer/AV sharing locks.
func atomicRenameClosed(src, dst string) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 4
	}
	var lastErr error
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

func (s *FramedWALStore) LoadState(root, lane string) (Snapshot, []Record, []DiagnosticWarning, error) {
	var snap Snapshot
	var tail []Record
	var warnings []DiagnosticWarning
	// An absent lane is read-only for callers outside a completion transaction.
	if _, err := os.Lstat(filepath.Join(s.baseDir, streamKey(root, lane))); errors.Is(err, os.ErrNotExist) {
		return emptySnapshot(CanonicalRoot(root), strings.TrimSpace(lane)), nil, nil, nil
	}
	err := s.WithLane(context.Background(), root, lane, func(l *LockedLane) error {
		var err error
		snap, tail, warnings, err = l.LoadState(root, lane)
		return err
	})
	return snap, tail, warnings, err
}

func emptySnapshot(root, lane string) Snapshot {
	return Snapshot{SchemaVersion: SchemaVersion, PolicyVersion: PolicyVersion, Root: root, Lane: lane, Operations: make(map[string]Record)}
}

func (l *LockedLane) LoadState(root, lane string) (Snapshot, []Record, []DiagnosticWarning, error) {
	if streamKey(root, lane) != l.key {
		return Snapshot{}, nil, nil, ErrNotEnrolled
	}
	cleanRoot, cleanLane := l.root, l.lane
	dir := filepath.Join(l.store.baseDir, l.key)
	if info, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return emptySnapshot(cleanRoot, cleanLane), nil, nil, nil
	} else if err != nil {
		return Snapshot{}, nil, nil, err
	} else if !info.IsDir() {
		return Snapshot{}, nil, nil, ErrSymlinkRejected
	}

	snap, _, err := readSnapshotFile(filepath.Join(dir, "snapshot.json"), cleanRoot, cleanLane)
	if err != nil {
		return Snapshot{}, nil, nil, err
	}
	tail, _, warnings, err := readWALFrames(filepath.Join(dir, "wal.log"))
	if err != nil {
		return Snapshot{}, nil, warnings, err
	}

	// Filter to tail records strictly beyond snap.CoveredSeq and detect sequence gaps
	var incremental []Record
	expectedNext := snap.CoveredSeq + 1
	for _, r := range tail {
		if r.Seq <= snap.CoveredSeq {
			continue
		}
		if r.Seq > expectedNext {
			warnings = append(warnings, DiagnosticWarning{
				Code:    "SEQUENCE_GAP",
				Message: fmt.Sprintf("missing WAL sequence numbers between %d and %d", expectedNext, r.Seq-1),
			})
		}
		if r.Seq >= expectedNext {
			expectedNext = r.Seq + 1
		}
		incremental = append(incremental, r)
	}
	return snap, incremental, warnings, nil
}

func (s *FramedWALStore) maybeLazySweepStreams() {
	marker := filepath.Join(s.baseDir, ".last_gc")
	if info, err := os.Lstat(marker); err == nil && (!info.Mode().IsRegular() || time.Since(info.ModTime()) < 15*time.Minute) {
		return
	}
	if err := writeAtomicRawSyncedFile(s.baseDir, marker, []byte("gc\n")); err != nil {
		return
	}
	_, _ = sweepStaleStreamsInDir(s.baseDir, DefaultStreamTTL, MaxResolvedStreams, false)
}

// SweepStaleStreams cleans expired/excess Continuity stream directories ONLY
// when they contain ZERO unconfirmed PREPARED/DISPATCHED operations, with no
// background goroutines.
func SweepStaleStreams(dataDir string, ttl time.Duration, maxKeep int, dryRun bool) (int, error) {
	if strings.TrimSpace(dataDir) == "" || !filepath.IsAbs(dataDir) {
		return 0, nil
	}
	baseDir := filepath.Join(filepath.Clean(dataDir), "runtime", "continuity")
	return sweepStaleStreamsInDir(baseDir, ttl, maxKeep, dryRun)
}

func sweepStaleStreamsInDir(baseDir string, ttl time.Duration, maxKeep int, dryRun bool) (int, error) {
	if ttl <= 0 {
		ttl = DefaultStreamTTL
	}
	entries, err := os.ReadDir(baseDir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-ttl)
	type candidateDir struct {
		path  string
		mtime time.Time
	}
	var resolvedKept []candidateDir
	removed := 0

	hasUnconfirmed := func(streamDir string) bool {
		snap, _, serr := readSnapshotFile(filepath.Join(streamDir, "snapshot.json"), "", "")
		if serr != nil {
			return true
		}
		tail, _, warnings, werr := readWALFrames(filepath.Join(streamDir, "wal.log"))
		if werr != nil || len(warnings) != 0 {
			return true
		}
		for _, r := range tail {
			applyRecordToSnapshot(&snap, r)
		}
		for _, op := range snap.Operations {
			if op.State == StatePrepared || op.State == StateDispatched || op.State == StateUnknown {
				return true
			}
		}
		return false
	}

	inspect := func(dir string) (time.Time, bool) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || hasUnconfirmed(dir) {
			return time.Time{}, false
		}
		latest := info.ModTime()
		for _, name := range []string{"wal.log", "snapshot.json"} {
			if f, err := os.Lstat(filepath.Join(dir, name)); err == nil && f.ModTime().After(latest) {
				latest = f.ModTime()
			}
		}
		return latest, true
	}
	remove := func(dir string, unchanged time.Time) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		lock, err := lockStream(ctx, baseDir, filepath.Base(dir))
		if err != nil {
			return false
		}
		defer releaseVerifiedLock(lock)
		stamp, ok := inspect(dir)
		return ok && stamp.Equal(unchanged) && (dryRun || os.RemoveAll(dir) == nil)
	}
	for _, ent := range entries {
		key := ent.Name()
		if !ent.IsDir() || len(key) != 32 {
			continue
		}
		if _, err := hex.DecodeString(key); err != nil {
			continue
		}
		dir := filepath.Join(baseDir, key)
		stamp, ok := inspect(dir)
		if !ok {
			continue
		}
		if stamp.Before(cutoff) {
			if remove(dir, stamp) {
				removed++
			}
			continue
		}
		resolvedKept = append(resolvedKept, candidateDir{dir, stamp})
	}
	if maxKeep > 0 && len(resolvedKept) > maxKeep {
		sort.Slice(resolvedKept, func(i, j int) bool { return resolvedKept[i].mtime.Before(resolvedKept[j].mtime) })
		for _, item := range resolvedKept[:len(resolvedKept)-maxKeep] {
			if remove(item.path, item.mtime) {
				removed++
			}
		}
	}
	return removed, nil
}
