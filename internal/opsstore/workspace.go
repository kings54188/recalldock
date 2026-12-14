package opsstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type rootMarker struct {
	Version     int    `json:"version"`
	StoreID     string `json:"store_id"`
	WorkspaceID string `json:"workspace_id"`
	Root        string `json:"root"`
	Identity    string `json:"identity"`
}

func sameOpsPath(a, b string) bool {
	ca, cb := expandOpsShortPath(a), expandOpsShortPath(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func normalizeOpsPath(path string) string {
	cleaned := filepath.Clean(path)
	if runtime.GOOS == "windows" && len(cleaned) >= 2 && cleaned[1] == ':' && cleaned[0] >= 'a' && cleaned[0] <= 'z' {
		cleaned = strings.ToUpper(cleaned[:1]) + cleaned[1:]
	}
	return cleaned
}

func canonicalRoot(root string) (string, string, error) {
	if !filepath.IsAbs(root) {
		return "", "", fmt.Errorf("root must be an absolute path: got %q", root)
	}
	if runtime.GOOS == "windows" && strings.HasPrefix(filepath.Clean(root), `\\`) {
		return "", "", fmt.Errorf("UNC network paths are not supported for operations workspace root: %q", root)
	}
	if len(root) > 1024 || !safeText(root, 1024) {
		return "", "", ErrIdentity
	}
	canonical, err := filepath.EvalSymlinks(root)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", fmt.Errorf("root does not exist; select an existing absolute directory %s: %w", root, os.ErrNotExist)
	}
	if err != nil {
		return "", "", err
	}
	root = normalizeOpsPath(canonical)
	identity, err := directoryIdentity(root)
	return root, identity, err
}

func readMarker(root string) (rootMarker, error) {
	var marker rootMarker
	dir := filepath.Join(root, ".recalldock")
	if info, err := os.Lstat(dir); err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
		return marker, ErrIdentity
	} else if err != nil && !os.IsNotExist(err) {
		return marker, err
	}
	path := filepath.Join(dir, "ops-root.json")
	info, err := os.Lstat(path)
	if err != nil {
		return marker, err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return marker, ErrIdentity
	}
	f, err := os.Open(path)
	if err != nil {
		return marker, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 || json.Unmarshal(b, &marker) != nil || marker.Version != 1 {
		return marker, ErrIdentity
	}
	return marker, nil
}

func (s *Store) workspace(q queryer, root, identity string) (string, error) {
	var id, storedRoot, storedIdentity string
	err := q.QueryRow("SELECT id,root,identity FROM workspaces WHERE root=?", root).Scan(&id, &storedRoot, &storedIdentity)
	marker, markerErr := readMarker(root)
	if errors.Is(err, sql.ErrNoRows) && markerErr == nil && marker.WorkspaceID != "" && marker.StoreID == s.ID && marker.Identity == identity && sameOpsPath(marker.Root, root) {
		err = q.QueryRow("SELECT id,root,identity FROM workspaces WHERE id=?", marker.WorkspaceID).Scan(&id, &storedRoot, &storedIdentity)
		if err == nil && !sameOpsPath(storedRoot, root) {
			return "", ErrIdentity
		}
	}
	if errors.Is(err, sql.ErrNoRows) && os.IsNotExist(markerErr) {
		return "", ErrNotFound
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err != nil || markerErr != nil || storedIdentity != identity || marker.StoreID != s.ID || marker.WorkspaceID != id || !sameOpsPath(marker.Root, root) || marker.Identity != identity {
		return "", ErrIdentity
	}
	return id, nil
}

type workspaceMarker struct {
	root, identity, id string
	directoryInfo      os.FileInfo
	fileInfo           os.FileInfo
	body               []byte
}

func (marker *workspaceMarker) write(f *os.File, body []byte) error {
	n, err := f.Write(body)
	marker.body = append([]byte(nil), body[:n]...)
	if err == nil && n != len(body) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = f.Sync()
	}
	if info, statErr := f.Stat(); statErr == nil {
		marker.fileInfo = info
	}
	return errors.Join(err, f.Close())
}

func (marker *workspaceMarker) cleanup(conn *sql.Conn) error {
	var exists int
	if err := conn.QueryRowContext(context.Background(), "SELECT count(*) FROM workspaces WHERE id=?", marker.id).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return nil
	}
	identity, err := directoryIdentity(marker.root)
	if err != nil || identity != marker.identity {
		return nil
	}
	dir := filepath.Join(marker.root, ".recalldock")
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !os.SameFile(info, marker.directoryInfo) {
		return nil
	}
	path := filepath.Join(dir, "ops-root.json")
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || marker.fileInfo == nil || !os.SameFile(info, marker.fileInfo) || info.Mode() != marker.fileInfo.Mode() || !info.ModTime().Equal(marker.fileInfo.ModTime()) {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	openedInfo, err := f.Stat()
	if err != nil || !os.SameFile(openedInfo, marker.fileInfo) {
		f.Close()
		return err
	}
	body, err := io.ReadAll(io.LimitReader(f, int64(len(marker.body)+1)))
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if !bytes.Equal(body, marker.body) {
		return nil
	}
	info, err = os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, marker.fileInfo) || info.Mode() != marker.fileInfo.Mode() || !info.ModTime().Equal(marker.fileInfo.ModTime()) {
		return nil
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDir(dir)
}

func (s *Store) createWorkspace(tx *sql.Tx, root, identity string) (string, *workspaceMarker, error) {
	var other string
	err := tx.QueryRow("SELECT root FROM workspaces WHERE identity=?", identity).Scan(&other)
	if err == nil {
		return "", nil, ErrIdentity
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", nil, err
	}
	id := "ws-" + randomID()
	dir := filepath.Join(root, ".recalldock")
	if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
		return "", nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", nil, ErrIdentity
	}
	body, _ := json.Marshal(rootMarker{1, s.ID, id, root, identity})
	f, err := os.OpenFile(filepath.Join(dir, "ops-root.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", nil, ErrIdentity
	}
	created := &workspaceMarker{root: root, identity: identity, id: id, directoryInfo: info}
	created.fileInfo, err = f.Stat()
	if err != nil {
		f.Close()
		return "", created, err
	}
	if err := created.write(f, body); err != nil {
		return "", created, err
	}
	if _, err := tx.Exec("INSERT INTO workspaces(id,root,identity) VALUES(?,?,?)", id, root, identity); err != nil {
		return "", created, err
	}
	return id, created, nil
}
