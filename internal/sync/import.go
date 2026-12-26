package sync

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"recalldock.local/recalldock/internal/store"
)

var (
	storeApplyPulledChunk = func(s *store.Store, targetKey, chunkID string, mutations []store.SyncMutation) error {
		return s.ApplyPulledChunk(targetKey, chunkID, mutations)
	}
)

// ─── Import (chunks → DB) ────────────────────────────────────────────────────

// Import reads the manifest and imports any chunks not yet in the local DB.
func (sy *Syncer) Import() (*ImportResult, error) {
	if err := sy.ensureCloudPreflight(""); err != nil {
		return nil, err
	}

	manifest, err := sy.readManifest()
	if err != nil {
		return nil, err
	}

	if len(manifest.Chunks) == 0 {
		return &ImportResult{}, nil
	}

	// Get chunks we've already imported
	knownChunks, err := storeGetSynced(sy.store, sy.chunkTrackingTargetKey(""))
	if err != nil {
		return nil, fmt.Errorf("get synced chunks: %w", err)
	}

	entries := manifest.Chunks
	if sy.importProject != "" {
		sy.importSessionProjects, err = sy.sessionProjectsForImport(entries)
		if err != nil {
			return nil, err
		}
	}
	if sy.cloudMode {
		return sy.importEntriesDependencySafe(entries, knownChunks, importModeCloud)
	}
	return sy.importEntriesDependencySafe(entries, knownChunks, importModeLocal)
}

func (sy *Syncer) ImportProject(project string) (*ImportResult, error) {
	project, err := sy.store.ResolveExistingProject(project)
	if err != nil {
		return nil, err
	}
	if err := sy.ensureCloudPreflight(project); err != nil {
		return nil, err
	}
	scoped := *sy
	scoped.importProject = project
	return scoped.Import()
}

type importMode string

const (
	importModeLocal                  importMode = "local"
	importModeCloud                  importMode = "cloud"
	recoveredMissingSessionDirectory            = "(recovered-missing-session)"
	recoveredMissingSessionStartedAt            = "1970-01-01 00:00:00"
)

func (sy *Syncer) importEntriesDependencySafe(entries []ChunkEntry, knownChunks map[string]bool, mode importMode) (*ImportResult, error) {
	result := &ImportResult{}
	pendingEntries := make([]ChunkEntry, 0, len(entries))
	for _, entry := range entries {
		// Skip already-imported chunks
		if knownChunks[entry.ID] {
			result.ChunksSkipped++
			continue
		}
		pendingEntries = append(pendingEntries, entry)
	}

	if len(pendingEntries) == 0 {
		return result, nil
	}
	var availableSessionIDs map[string]struct{}
	availableSessionIDsLoaded := false

	lastErrors := map[string]error{}
	for pass := 1; len(pendingEntries) > 0; pass++ {
		progress := false
		nextPending := make([]ChunkEntry, 0, len(pendingEntries))

		for _, entry := range pendingEntries {
			// Read the chunk via transport
			chunk, err := sy.readChunkData(entry.ID)
			if err != nil {
				if errors.Is(err, ErrChunkNotFound) {
					if mode == importModeCloud {
						return nil, fmt.Errorf("read chunk %s: manifest references missing remote chunk", entry.ID)
					}
					result.ChunksSkipped++
					continue
				}
				return nil, fmt.Errorf("read chunk %s: %w", entry.ID, err)
			}

			if sy.importProject != "" {
				chunk, err = sy.filterImportProject(chunk)
				if err != nil {
					return nil, fmt.Errorf("scope chunk %s: %w", entry.ID, err)
				}
				if len(chunk.Mutations) == 0 {
					result.ChunksSkipped++
					continue
				}
			}

			appliedMutations, err := sy.importMutationChunkWithMutations(entry.ID, chunk)
			if err != nil {
				if mode == importModeLocal {
					if !availableSessionIDsLoaded {
						var loadErr error
						availableSessionIDs, loadErr = sy.sessionIDsAvailableInChunks(entries, knownChunks)
						if loadErr != nil {
							return nil, loadErr
						}
						availableSessionIDsLoaded = true
					}
					recoveredChunk, recovered, recoveryErr := sy.recoverLocalMissingSessionDependencies(chunk, availableSessionIDs)
					if recoveryErr != nil {
						return nil, recoveryErr
					}
					if recovered {
						if retryMutations, retryErr := sy.importMutationChunkWithMutations(entry.ID, recoveredChunk); retryErr == nil {
							chunk = recoveredChunk
							appliedMutations = retryMutations
							goto imported
						} else {
							err = retryErr
						}
					}
				}
				lastErrors[entry.ID] = importDependencyError(chunk, err)
				nextPending = append(nextPending, entry)
				continue
			}

		imported:
			importResult := estimateMutationImportResultFromMutations(appliedMutations)
			knownChunks[entry.ID] = true
			delete(lastErrors, entry.ID)

			result.ChunksImported++
			result.SessionsImported += importResult.SessionsImported
			result.ObservationsImported += importResult.ObservationsImported
			result.PromptsImported += importResult.PromptsImported
			progress = true
		}

		if !progress {
			if len(nextPending) == 0 {
				return result, nil
			}
			stalled := nextPending[0]
			return nil, fmt.Errorf("dependency-safe %s import stalled after %d pass(es); chunk %s: %w", mode, pass, stalled.ID, lastErrors[stalled.ID])
		}

		pendingEntries = nextPending
	}

	return result, nil
}

func (sy *Syncer) sessionProjectsForImport(entries []ChunkEntry) (map[string]string, error) {
	projects := map[string]string{}
	for _, entry := range entries {
		chunk, err := sy.readChunkData(entry.ID)
		if errors.Is(err, ErrChunkNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, mutation := range buildImportMutations(chunk) {
			if mutation.Entity != store.SyncEntitySession {
				continue
			}
			var session store.Session
			if err := decodeSyncPayloadForProject([]byte(mutation.Payload), &session); err != nil {
				return nil, err
			}
			owner, _ := store.NormalizeProject(session.Project)
			if owner == "" {
				owner, _ = store.NormalizeProject(mutation.Project)
			}
			if previous := projects[mutation.EntityKey]; previous != "" && owner != "" && previous != owner {
				return nil, fmt.Errorf("project_scope_mismatch: session has conflicting projects across chunks")
			}
			if owner != "" {
				projects[mutation.EntityKey] = owner
			}
		}
	}
	return projects, nil
}

func (sy *Syncer) filterImportProject(chunk ChunkData) (ChunkData, error) {
	sessionProjects := make(map[string]string, len(chunk.Sessions))
	for _, session := range chunk.Sessions {
		sessionProjects[session.ID], _ = store.NormalizeProject(session.Project)
	}
	mutations := buildImportMutations(chunk)
	for _, mutation := range mutations {
		if mutation.Entity != store.SyncEntitySession {
			continue
		}
		var session store.Session
		if err := decodeSyncPayloadForProject([]byte(mutation.Payload), &session); err != nil {
			return ChunkData{}, err
		}
		sessionProjects[mutation.EntityKey], _ = store.NormalizeProject(session.Project)
	}
	filtered := ChunkData{}
	for _, mutation := range mutations {
		var payload map[string]json.RawMessage
		if err := decodeSyncPayloadForProject([]byte(mutation.Payload), &payload); err != nil {
			return ChunkData{}, err
		}
		if payload == nil {
			return ChunkData{}, fmt.Errorf("sync mutation payload must be a JSON object")
		}
		var inner, sessionID string
		if raw := payload["project"]; raw != nil {
			if err := json.Unmarshal(raw, &inner); err != nil {
				return ChunkData{}, err
			}
		}
		if raw := payload["session_id"]; raw != nil {
			if err := json.Unmarshal(raw, &sessionID); err != nil {
				return ChunkData{}, err
			}
		}
		inner, _ = store.NormalizeProject(inner)
		outer, _ := store.NormalizeProject(mutation.Project)
		if inner != "" && outer != "" && inner != outer {
			return ChunkData{}, fmt.Errorf("project_scope_mismatch: mutation and payload projects differ")
		}
		owner := inner
		if owner == "" {
			owner = outer
		}
		if owner == "" && sessionID != "" {
			owner = sessionProjects[sessionID]
			if owner == "" {
				owner = sy.importSessionProjects[sessionID]
			}
			if owner == "" {
				var err error
				owner, err = sy.store.SessionProject(sessionID)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return ChunkData{}, err
				}
			}
		}
		if owner != sy.importProject {
			continue
		}
		if sessionOwner := sy.importSessionProjects[sessionID]; sessionID != "" && sessionOwner != "" && sessionOwner != sy.importProject {
			return ChunkData{}, fmt.Errorf("project_scope_mismatch: session dependency belongs to another project")
		}
		mutation.Project = sy.importProject
		if inner == "" {
			payload["project"], _ = json.Marshal(sy.importProject)
			raw, err := json.Marshal(payload)
			if err != nil {
				return ChunkData{}, err
			}
			mutation.Payload = string(raw)
		}
		filtered.Mutations = append(filtered.Mutations, mutation)
	}
	return filtered, nil
}

func (sy *Syncer) importMutationChunkWithMutations(chunkID string, chunk ChunkData) ([]store.SyncMutation, error) {
	mutations := buildImportMutations(chunk)
	ordered := orderMutationsForApply(mutations)
	var err error
	if sy.importProject != "" {
		err = sy.store.ApplyPulledChunkForProject(sy.chunkTrackingTargetKey(""), chunkID, ordered, sy.importProject)
	} else {
		err = storeApplyPulledChunk(sy.store, sy.chunkTrackingTargetKey(""), chunkID, ordered)
	}
	return mutations, err
}

func importDependencyError(chunk ChunkData, err error) error {
	mutations := buildImportMutations(chunk)
	referenced := referencedSessionIDsFromNonSessionUpserts(mutations)
	if len(referenced) == 0 {
		return err
	}
	sessions := make([]string, 0, len(referenced))
	for sessionID := range referenced {
		sessions = append(sessions, sessionID)
	}
	sort.Strings(sessions)
	return fmt.Errorf("%w; pending session dependencies: %s", err, strings.Join(sessions, ", "))
}

func (sy *Syncer) sessionIDsAvailableInChunks(entries []ChunkEntry, knownChunks map[string]bool) (map[string]struct{}, error) {
	available := make(map[string]struct{})
	for _, entry := range entries {
		chunk, err := sy.readChunkData(entry.ID)
		if err != nil {
			if errors.Is(err, ErrChunkNotFound) || knownChunks[entry.ID] {
				continue
			}
			return nil, fmt.Errorf("read chunk %s: %w", entry.ID, err)
		}

		if sy.importProject != "" {
			chunk, err = sy.filterImportProject(chunk)
			if err != nil {
				return nil, fmt.Errorf("scope chunk %s: %w", entry.ID, err)
			}
		}
		for _, mutation := range buildImportMutations(chunk) {
			if mutation.Entity != store.SyncEntitySession || mutation.Op != store.SyncOpUpsert {
				continue
			}
			sessionID := strings.TrimSpace(mutation.EntityKey)
			if sessionID != "" {
				available[sessionID] = struct{}{}
			}
		}
	}
	return available, nil
}

func (sy *Syncer) recoverLocalMissingSessionDependencies(chunk ChunkData, availableSessionIDs map[string]struct{}) (ChunkData, bool, error) {
	mutations := buildImportMutations(chunk)
	projectsBySession := referencedSessionProjectsFromNonSessionUpserts(mutations)
	if len(projectsBySession) == 0 {
		return chunk, false, nil
	}

	missingIDs := make([]string, 0, len(projectsBySession))
	for sessionID := range projectsBySession {
		if _, available := availableSessionIDs[sessionID]; available {
			continue
		}
		_, err := sy.store.GetSession(sessionID)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return chunk, false, fmt.Errorf("check recovered session dependency %s: %w", sessionID, err)
		}
		missingIDs = append(missingIDs, sessionID)
	}
	if len(missingIDs) == 0 {
		return chunk, false, nil
	}

	sort.Strings(missingIDs)
	recovered := chunk
	stubSessions := make([]store.Session, 0, len(missingIDs))
	for _, sessionID := range missingIDs {
		stubSessions = append(stubSessions, store.Session{
			ID:        sessionID,
			Project:   projectsBySession[sessionID],
			Directory: recoveredMissingSessionDirectory,
			StartedAt: recoveredMissingSessionStartedAt,
		})
	}
	recovered.Sessions = append(stubSessions, recovered.Sessions...)
	return recovered, true, nil
}

func buildImportMutations(chunk ChunkData) []store.SyncMutation {
	if len(chunk.Mutations) == 0 {
		return synthesizeMutationsFromChunk(chunk)
	}

	explicit := chunk.Mutations
	requiredSessionIDs := referencedSessionIDsFromMutations(explicit)
	synthesized := synthesizeMutationsFromChunk(chunk)
	if len(synthesized) == 0 {
		return explicit
	}

	explicitKeys := make(map[string]struct{}, len(explicit))
	for _, mutation := range explicit {
		explicitKeys[mutationIdentityKey(mutation)] = struct{}{}
	}

	retainedSynthesized := make([]store.SyncMutation, 0, len(synthesized))
	for _, mutation := range synthesized {
		if _, exists := explicitKeys[mutationIdentityKey(mutation)]; exists {
			continue
		}
		retainedSynthesized = append(retainedSynthesized, mutation)
	}
	for sessionID := range referencedSessionIDsFromNonSessionUpserts(retainedSynthesized) {
		requiredSessionIDs[sessionID] = struct{}{}
	}

	merged := make([]store.SyncMutation, 0, len(synthesized)+len(explicit))
	for _, mutation := range retainedSynthesized {
		if mutation.Entity == store.SyncEntitySession && mutation.Op == store.SyncOpUpsert {
			if _, required := requiredSessionIDs[strings.TrimSpace(mutation.EntityKey)]; !required {
				continue
			}
		}
		merged = append(merged, mutation)
	}
	merged = append(merged, explicit...)
	return merged
}

func referencedSessionIDsFromMutations(mutations []store.SyncMutation) map[string]struct{} {
	required := make(map[string]struct{})
	for _, mutation := range mutations {
		if mutation.Op != store.SyncOpUpsert {
			continue
		}
		switch mutation.Entity {
		case store.SyncEntitySession:
			sessionID := strings.TrimSpace(mutation.EntityKey)
			if sessionID != "" {
				required[sessionID] = struct{}{}
			}
		case store.SyncEntityObservation, store.SyncEntityPrompt:
			var payload struct {
				SessionID string `json:"session_id"`
			}
			if err := decodeSyncPayloadForProject([]byte(mutation.Payload), &payload); err != nil {
				continue
			}
			sessionID := strings.TrimSpace(payload.SessionID)
			if sessionID != "" {
				required[sessionID] = struct{}{}
			}
		}
	}
	return required
}

func referencedSessionIDsFromNonSessionUpserts(mutations []store.SyncMutation) map[string]struct{} {
	required := make(map[string]struct{})
	for _, mutation := range mutations {
		if mutation.Op != store.SyncOpUpsert {
			continue
		}
		switch mutation.Entity {
		case store.SyncEntityObservation, store.SyncEntityPrompt:
			var payload struct {
				SessionID string `json:"session_id"`
			}
			if err := decodeSyncPayloadForProject([]byte(mutation.Payload), &payload); err != nil {
				continue
			}
			sessionID := strings.TrimSpace(payload.SessionID)
			if sessionID != "" {
				required[sessionID] = struct{}{}
			}
		}
	}
	return required
}

func referencedSessionProjectsFromNonSessionUpserts(mutations []store.SyncMutation) map[string]string {
	projects := make(map[string]string)
	for _, mutation := range mutations {
		if mutation.Op != store.SyncOpUpsert {
			continue
		}
		switch mutation.Entity {
		case store.SyncEntityObservation, store.SyncEntityPrompt:
			var payload struct {
				SessionID string  `json:"session_id"`
				Project   *string `json:"project"`
			}
			if err := decodeSyncPayloadForProject([]byte(mutation.Payload), &payload); err != nil {
				continue
			}
			sessionID := strings.TrimSpace(payload.SessionID)
			if sessionID == "" {
				continue
			}
			project, _ := store.NormalizeProject(strings.TrimSpace(mutation.Project))
			project = strings.TrimSpace(project)
			if project == "" && payload.Project != nil {
				project, _ = store.NormalizeProject(strings.TrimSpace(*payload.Project))
				project = strings.TrimSpace(project)
			}
			if existing := strings.TrimSpace(projects[sessionID]); existing == "" || (project != "" && project < existing) {
				projects[sessionID] = project
			}
		}
	}
	return projects
}

func orderMutationsForApply(mutations []store.SyncMutation) []store.SyncMutation {
	if len(mutations) <= 1 {
		return mutations
	}
	// Classify into 6 priority buckets in two O(N) passes with one allocation.
	var counts [6]int
	bucketOf := func(m store.SyncMutation) int {
		switch {
		case m.Entity == store.SyncEntitySession && m.Op == store.SyncOpUpsert:
			return 0
		case m.Entity == store.SyncEntitySession && m.Op == store.SyncOpDelete:
			return 5
		case m.Op == store.SyncOpDelete:
			return 4
		case m.Entity == store.SyncEntityObservation || m.Entity == store.SyncEntityPrompt:
			return 1
		case m.Entity == store.SyncEntityRelation || m.Entity == store.SyncEntityDependency || m.Entity == store.SyncEntityResourceDependency:
			return 2
		default:
			return 3
		}
	}
	for _, mutation := range mutations {
		counts[bucketOf(mutation)]++
	}
	var offsets [6]int
	pos := 0
	for i := range counts {
		offsets[i] = pos
		pos += counts[i]
	}
	ordered := make([]store.SyncMutation, len(mutations))
	for _, mutation := range mutations {
		b := bucketOf(mutation)
		ordered[offsets[b]] = mutation
		offsets[b]++
	}
	return ordered
}

type synthesizedSessionPayload struct {
	ID        string  `json:"id"`
	Project   string  `json:"project"`
	Directory string  `json:"directory"`
	StartedAt string  `json:"started_at"`
	EndedAt   *string `json:"ended_at"`
	Summary   *string `json:"summary"`
}

type synthesizedObservationPayload struct {
	SyncID          string  `json:"sync_id"`
	SessionID       string  `json:"session_id"`
	Type            string  `json:"type"`
	MemoryClass     string  `json:"memory_class"`
	MemoryPath      string  `json:"memory_path"`
	Abstract        string  `json:"abstract"`
	Overview        string  `json:"overview"`
	SummaryState    string  `json:"summary_state"`
	SummaryRevision int     `json:"summary_revision"`
	StaleAt         *string `json:"stale_at"`
	StaleReason     *string `json:"stale_reason"`
	Title           string  `json:"title"`
	Content         string  `json:"content"`
	ToolName        *string `json:"tool_name"`
	Project         *string `json:"project"`
	Scope           string  `json:"scope"`
	TopicKey        *string `json:"topic_key"`
	RevisionCount   int     `json:"revision_count"`
	DuplicateCount  int     `json:"duplicate_count"`
	LastSeenAt      *string `json:"last_seen_at"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	Deleted         bool    `json:"deleted"`
	DeletedAt       *string `json:"deleted_at"`
	HardDelete      bool    `json:"hard_delete"`
}

type synthesizedPromptPayload struct {
	SyncID    string `json:"sync_id"`
	SessionID string `json:"session_id"`
	Content   string `json:"content"`
	Project   string `json:"project"`
	CreatedAt string `json:"created_at"`
}

func marshalCompactJSON(buf *bytes.Buffer, enc *json.Encoder, value any) (string, error) {
	buf.Reset()
	if err := enc.Encode(value); err != nil {
		return "", err
	}
	raw := buf.Bytes()
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	return string(raw), nil
}

func synthesizeMutationsFromChunk(chunk ChunkData) []store.SyncMutation {
	mutations := make([]store.SyncMutation, 0, len(chunk.Sessions)+len(chunk.Observations)+len(chunk.Prompts))
	buf := jsonBufPool.Get().(*bytes.Buffer)
	enc := json.NewEncoder(buf)
	defer func() {
		if buf.Cap() <= maxPooledJSONBufSize {
			buf.Reset()
			jsonBufPool.Put(buf)
		}
	}()

	for _, session := range chunk.Sessions {
		payload, err := marshalCompactJSON(buf, enc, synthesizedSessionPayload{
			ID:        session.ID,
			Project:   session.Project,
			Directory: session.Directory,
			StartedAt: session.StartedAt,
			EndedAt:   session.EndedAt,
			Summary:   session.Summary,
		})
		if err != nil {
			continue
		}
		mutations = append(mutations, store.SyncMutation{
			Entity:    store.SyncEntitySession,
			EntityKey: strings.TrimSpace(session.ID),
			Op:        store.SyncOpUpsert,
			Payload:   payload,
		})
	}
	for _, obs := range chunk.Observations {
		op := store.SyncOpUpsert
		if obs.DeletedAt != nil {
			op = store.SyncOpDelete
		}
		memoryClass := strings.TrimSpace(obs.MemoryClass)
		if memoryClass == "" {
			memoryClass = store.MemoryClassForType(obs.Type)
		}
		payload, err := marshalCompactJSON(buf, enc, synthesizedObservationPayload{
			SyncID:          obs.SyncID,
			SessionID:       obs.SessionID,
			Type:            obs.Type,
			MemoryClass:     memoryClass,
			MemoryPath:      obs.MemoryPath,
			Abstract:        obs.Abstract,
			Overview:        obs.Overview,
			SummaryState:    obs.SummaryState,
			SummaryRevision: obs.SummaryRevision,
			StaleAt:         obs.StaleAt,
			StaleReason:     obs.StaleReason,
			Title:           obs.Title,
			Content:         obs.Content,
			ToolName:        obs.ToolName,
			Project:         obs.Project,
			Scope:           obs.Scope,
			TopicKey:        obs.TopicKey,
			RevisionCount:   obs.RevisionCount,
			DuplicateCount:  obs.DuplicateCount,
			LastSeenAt:      obs.LastSeenAt,
			CreatedAt:       obs.CreatedAt,
			UpdatedAt:       obs.UpdatedAt,
			Deleted:         obs.DeletedAt != nil,
			DeletedAt:       obs.DeletedAt,
			HardDelete:      false,
		})
		if err != nil {
			continue
		}
		mutations = append(mutations, store.SyncMutation{
			Entity:    store.SyncEntityObservation,
			EntityKey: strings.TrimSpace(obs.SyncID),
			Op:        op,
			Payload:   payload,
		})
	}
	for _, prompt := range chunk.Prompts {
		payload, err := marshalCompactJSON(buf, enc, synthesizedPromptPayload{
			SyncID:    prompt.SyncID,
			SessionID: prompt.SessionID,
			Content:   prompt.Content,
			Project:   prompt.Project,
			CreatedAt: prompt.CreatedAt,
		})
		if err != nil {
			continue
		}
		mutations = append(mutations, store.SyncMutation{
			Entity:    store.SyncEntityPrompt,
			EntityKey: strings.TrimSpace(prompt.SyncID),
			Op:        store.SyncOpUpsert,
			Payload:   payload,
		})
	}
	return mutations
}

func estimateMutationImportResult(chunk ChunkData) *store.ImportResult {
	return estimateMutationImportResultFromMutations(buildImportMutations(chunk))
}

func estimateMutationImportResultFromMutations(mutations []store.SyncMutation) *store.ImportResult {
	effective := effectiveMutationsFromSlice(mutations)
	res := &store.ImportResult{}
	for _, mutation := range effective {
		if mutation.Op == store.SyncOpDelete {
			continue
		}
		switch mutation.Entity {
		case store.SyncEntitySession:
			res.SessionsImported++
		case store.SyncEntityObservation:
			res.ObservationsImported++
		case store.SyncEntityPrompt:
			res.PromptsImported++
		case store.SyncEntityDependency:
			res.DependenciesImported++
		case store.SyncEntityResourceDependency:
			res.ResourceDependenciesImported++
		}
	}
	return res
}

func effectiveMutationsFromSlice(mutations []store.SyncMutation) []store.SyncMutation {
	if len(mutations) <= 1 {
		return mutations
	}

	lastByIdentity := make(map[string]int, len(mutations))
	for idx, mutation := range mutations {
		lastByIdentity[mutationIdentityKey(mutation)] = idx
	}

	effective := make([]store.SyncMutation, 0, len(lastByIdentity))
	for idx, mutation := range mutations {
		if lastByIdentity[mutationIdentityKey(mutation)] != idx {
			continue
		}
		effective = append(effective, mutation)
	}

	return effective
}
