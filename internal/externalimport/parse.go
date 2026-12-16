// Package externalimport converts common assistant exports into RecallDock's
// exchange format. It performs no filesystem or database access.
package externalimport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/store"
)

// ParseJSON accepts ChatGPT conversations.json and Claude conversation exports.
func ParseJSON(raw []byte, source string) (*store.ExportData, error) {
	var roots []json.RawMessage
	if err := json.Unmarshal(raw, &roots); err != nil {
		var root map[string]json.RawMessage
		if err2 := json.Unmarshal(raw, &root); err2 != nil {
			return nil, fmt.Errorf("parse export JSON: %w", err)
		}
		if v := root["conversations"]; len(v) > 0 {
			if err := json.Unmarshal(v, &roots); err != nil {
				return nil, fmt.Errorf("parse conversations: %w", err)
			}
		} else {
			roots = []json.RawMessage{raw}
		}
	}
	data := newData()
	for _, item := range roots {
		var obj map[string]any
		if err := json.Unmarshal(item, &obj); err != nil {
			return nil, err
		}
		title := stringField(obj, "title", "name")
		// Unknown creation times must not change on replay. The epoch denotes
		// an unknown source date; ExportedAt still records this parse time.
		started := normalizeTime(stringField(obj, "create_time", "created_at", "createdAt"), unknownCreatedAt)
		parts := []string{}
		provider := "claude"
		if mapping, ok := obj["mapping"].(map[string]any); ok {
			provider = "chatgpt"
			keys, err := conversationPath(mapping, stringField(obj, "current_node"))
			if err != nil {
				return nil, fmt.Errorf("conversation %q: %w", title, err)
			}
			for _, k := range keys {
				node, _ := mapping[k].(map[string]any)
				msg, _ := node["message"].(map[string]any)
				if msg == nil {
					continue
				}
				author, _ := msg["author"].(map[string]any)
				role := stringField(author, "role")
				if role != "user" && role != "assistant" {
					continue
				}
				content, _ := msg["content"].(map[string]any)
				if content == nil {
					continue
				}
				parts = append(parts, role+": "+extractText(content["parts"]))
			}
		} else {
			messages, _ := obj["chat_messages"].([]any)
			if messages == nil {
				messages, _ = obj["messages"].([]any)
			}
			for _, rawMsg := range messages {
				m, _ := rawMsg.(map[string]any)
				role := firstNonEmpty(stringField(m, "sender", "role"), stringField(asMap(m["sender"]), "type"))
				if role != "human" && role != "user" && role != "assistant" {
					continue
				}
				if role == "human" {
					role = "user"
				}
				parts = append(parts, role+": "+extractText(m["text"]))
			}
		}
		content := strings.TrimSpace(strings.Join(parts, "\n\n"))
		if content == "" {
			continue
		}
		if title == "" {
			title = firstLine(content)
		}
		identity := stringField(obj, "uuid", "id", "conversation_id")
		if identity == "" {
			identity = "content:" + stableID(title, content)
		} else {
			identity = "id:" + identity
		}
		id := stableID(provider, identity)
		appendConversation(data, id, title, content, started, source)
	}
	if len(data.Observations) == 0 {
		return nil, errors.New("no user/assistant messages found in export")
	}
	return data, nil
}

// ParseMarkdownBatch reads one Markdown file or every Markdown file below a directory.
func ParseMarkdownBatch(path string) (*store.ExportData, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	files := []string{}
	if !info.IsDir() {
		files = append(files, path)
	} else {
		err = filepath.WalkDir(path, func(p string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if !d.IsDir() && strings.EqualFold(filepath.Ext(p), ".md") {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(files)
	data := newData()
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		body := strings.TrimSpace(string(raw))
		if body == "" {
			continue
		}
		title := filepath.Base(file)
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				title = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "# "))
				break
			}
		}
		appendConversation(data, stableID(file, body), title, body, unknownCreatedAt, "markdown")
	}
	if len(data.Observations) == 0 {
		return nil, errors.New("no non-empty Markdown files found")
	}
	return data, nil
}

func newData() *store.ExportData {
	return &store.ExportData{Version: "0.1.0", ExportedAt: time.Now().UTC().Format(time.RFC3339Nano)}
}

const unknownCreatedAt = "1970-01-01T00:00:00Z"

// ChatGPT mapping keys are opaque IDs. Follow the selected branch backwards,
// then reverse it to recover conversation order without mixing alternate replies.
func conversationPath(mapping map[string]any, current string) ([]string, error) {
	if current == "" {
		parents := map[string]bool{}
		keys := make([]string, 0, len(mapping))
		for key, raw := range mapping {
			keys = append(keys, key)
			if parent := stringField(asMap(raw), "parent"); parent != "" {
				parents[parent] = true
			}
		}
		if len(parents) == 0 {
			// Preserve compatibility with flat exports that contain no graph.
			sort.Slice(keys, func(i, j int) bool {
				a := stringField(asMap(asMap(mapping[keys[i]])["message"]), "create_time")
				b := stringField(asMap(asMap(mapping[keys[j]])["message"]), "create_time")
				if a != b {
					return a < b
				}
				return keys[i] < keys[j]
			})
			return keys, nil
		}
		for _, key := range keys {
			if !parents[key] {
				if current != "" {
					return nil, errors.New("mapping has multiple branches but no current_node")
				}
				current = key
			}
		}
		if current == "" {
			return nil, errors.New("mapping has no terminal node")
		}
	}
	seen := map[string]bool{}
	path := []string{}
	for current != "" {
		if seen[current] {
			return nil, errors.New("mapping parent cycle")
		}
		node, ok := mapping[current].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("mapping node %q is missing or invalid", current)
		}
		seen[current] = true
		path = append(path, current)
		current = stringField(node, "parent")
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	return path, nil
}

func appendConversation(d *store.ExportData, id, title, content, created, source string) {
	created = normalizeTime(created, d.ExportedAt)
	end := created
	d.Sessions = append(d.Sessions, store.Session{ID: "external-" + id, Directory: "external-import/" + source, StartedAt: created, EndedAt: &end, Summary: ptr(title), Origin: store.SessionOriginOperator})
	d.Observations = append(d.Observations, store.Observation{SyncID: "external-" + id, SessionID: "external-" + id, Type: "conversation", MemoryClass: store.MemoryClassAgent, Title: title, Content: content, Scope: "global", CreatedAt: created, UpdatedAt: created, RevisionCount: 1, DuplicateCount: 1})
}
func stableID(a, b string) string {
	h := sha256.Sum256([]byte(a + "\x00" + b))
	return hex.EncodeToString(h[:16])
}
func stringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		if n, ok := m[k].(float64); ok && n > 0 {
			return time.Unix(int64(n), 0).UTC().Format(time.RFC3339Nano)
		}
	}
	return ""
}
func extractText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		out := []string{}
		for _, p := range x {
			if s, ok := p.(string); ok {
				if strings.TrimSpace(s) != "" {
					out = append(out, s)
				}
			} else if m, ok := p.(map[string]any); ok {
				if s := extractText(m); strings.TrimSpace(s) != "" {
					out = append(out, s)
				}
			}
		}
		return strings.Join(out, "\n")
	case map[string]any:
		return firstNonEmpty(stringField(x, "text"), stringField(asMap(x["content"]), "text"))
	}
	return ""
}
func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }
func normalizeTime(s, fallback string) string {
	if n, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return n.UTC().Format(time.RFC3339Nano)
	}
	if n, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return n.UTC().Format(time.RFC3339Nano)
	}
	return fallback
}
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			return strings.TrimSpace(line)
		}
	}
	return "Imported conversation"
}
func ptr(s string) *string { return &s }
