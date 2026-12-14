package sync

import (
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
	availableSessionIDs := map[string]struct{}{}
	if mode == importModeLocal {
		var err error
		availableSessionIDs, err = sy.sessionIDsAvailableInChunks(entries, knownChunks)
		if err != nil {
			return nil, err
		}
	}

	lastErrors := map[string]error{}
	for pass := 1; len(pendingEntries) > 0; pass++ {
		progress := false
		nextPending := make([]ChunkEntry, 0, len(pendingEntries))

		for _, entry := range pendingEntries {
			// Read the chunk via transport
			chunkJSON, err := sy.readChunk(entry.ID)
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

			var chunk ChunkData
			if err := json.Unmarshal(chunkJSON, &chunk); err != nil {
				return nil, fmt.Errorf("parse chunk %s: %w", entry.ID, err)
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

			if err := sy.importMutationChunk(entry.ID, chunk); err != nil {
				if mode == importModeLocal {
					recoveredChunk, recovered, recoveryErr := sy.recoverLocalMissingSessionDependencies(chunk, availableSessionIDs)
					if recoveryErr != nil {
						return nil, recoveryErr
					}
					if recovered {
						if retryErr := sy.importMutationChunk(entry.ID, recoveredChunk); retryErr == nil {
							chunk = recoveredChunk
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
			importResult := estimateMutationImportResult(chunk)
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
		raw, err := sy.readChunk(entry.ID)
		if errors.Is(err, ErrChunkNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var chunk ChunkData
		if err := json.Unmarshal(raw, &chunk); err != nil {
			return nil, fmt.Errorf("parse chunk %s: %w", entry.ID, err)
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

func (sy *Syncer) importMutationChunk(chunkID string, chunk ChunkData) error {
	mutations := buildImportMutations(chunk)
	mutations = orderMutationsForApply(mutations)
	if sy.importProject != "" {
		return sy.store.ApplyPulledChunkForProject(sy.chunkTrackingTargetKey(""), chunkID, mutations, sy.importProject)
	}
	return storeApplyPulledChunk(sy.store, sy.chunkTrackingTargetKey(""), chunkID, mutations)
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
		chunkJSON, err := sy.readChunk(entry.ID)
		if err != nil {
			if errors.Is(err, ErrChunkNotFound) || knownChunks[entry.ID] {
				continue
			}
			return nil, fmt.Errorf("read chunk %s: %w", entry.ID, err)
		}

		var chunk ChunkData
		if err := json.Unmarshal(chunkJSON, &chunk); err != nil {
			if knownChunks[entry.ID] {
				continue
			}
			return nil, fmt.Errorf("parse chunk %s: %w", entry.ID, err)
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
	sessionUpserts := make([]store.SyncMutation, 0, len(mutations))
	observationUpserts := make([]store.SyncMutation, 0, len(mutations))
	graphUpserts := make([]store.SyncMutation, 0, len(mutations))
	otherUpserts := make([]store.SyncMutation, 0, len(mutations))
	otherDeletes := make([]store.SyncMutation, 0, len(mutations))
	sessionDeletes := make([]store.SyncMutation, 0, len(mutations))

	for _, mutation := range mutations {
		switch {
		case mutation.Entity == store.SyncEntitySession && mutation.Op == store.SyncOpUpsert:
			sessionUpserts = append(sessionUpserts, mutation)
		case mutation.Entity == store.SyncEntitySession && mutation.Op == store.SyncOpDelete:
			sessionDeletes = append(sessionDeletes, mutation)
		case mutation.Op == store.SyncOpDelete:
			otherDeletes = append(otherDeletes, mutation)
		case mutation.Entity == store.SyncEntityObservation || mutation.Entity == store.SyncEntityPrompt:
			observationUpserts = append(observationUpserts, mutation)
		case mutation.Entity == store.SyncEntityRelation || mutation.Entity == store.SyncEntityDependency || mutation.Entity == store.SyncEntityResourceDependency:
			graphUpserts = append(graphUpserts, mutation)
		default:
			otherUpserts = append(otherUpserts, mutation)
		}
	}

	ordered := make([]store.SyncMutation, 0, len(mutations))
	ordered = append(ordered, sessionUpserts...)
	ordered = append(ordered, observationUpserts...)
	ordered = append(ordered, graphUpserts...)
	ordered = append(ordered, otherUpserts...)
	ordered = append(ordered, otherDeletes...)
	ordered = append(ordered, sessionDeletes...)
	return ordered
}

func synthesizeMutationsFromChunk(chunk ChunkData) []store.SyncMutation {
	mutations := make([]store.SyncMutation, 0, len(chunk.Sessions)+len(chunk.Observations)+len(chunk.Prompts))
	for _, session := range chunk.Sessions {
		payload, err := json.Marshal(map[string]any{
			"id":         session.ID,
			"project":    session.Project,
			"directory":  session.Directory,
			"started_at": session.StartedAt,
			"ended_at":   session.EndedAt,
			"summary":    session.Summary,
		})
		if err != nil {
			continue
		}
		mutations = append(mutations, store.SyncMutation{
			Entity:    store.SyncEntitySession,
			EntityKey: strings.TrimSpace(session.ID),
			Op:        store.SyncOpUpsert,
			Payload:   string(payload),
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
		payload, err := json.Marshal(map[string]any{
			"sync_id":          obs.SyncID,
			"session_id":       obs.SessionID,
			"type":             obs.Type,
			"memory_class":     memoryClass,
			"memory_path":      obs.MemoryPath,
			"abstract":         obs.Abstract,
			"overview":         obs.Overview,
			"summary_state":    obs.SummaryState,
			"summary_revision": obs.SummaryRevision,
			"stale_at":         obs.StaleAt,
			"stale_reason":     obs.StaleReason,
			"title":            obs.Title,
			"content":          obs.Content,
			"tool_name":        obs.ToolName,
			"project":          obs.Project,
			"scope":            obs.Scope,
			"topic_key":        obs.TopicKey,
			"revision_count":   obs.RevisionCount,
			"duplicate_count":  obs.DuplicateCount,
			"last_seen_at":     obs.LastSeenAt,
			"created_at":       obs.CreatedAt,
			"updated_at":       obs.UpdatedAt,
			"deleted":          obs.DeletedAt != nil,
			"deleted_at":       obs.DeletedAt,
			"hard_delete":      false,
		})
		if err != nil {
			continue
		}
		mutations = append(mutations, store.SyncMutation{
			Entity:    store.SyncEntityObservation,
			EntityKey: strings.TrimSpace(obs.SyncID),
			Op:        op,
			Payload:   string(payload),
		})
	}
	for _, prompt := range chunk.Prompts {
		payload, err := json.Marshal(map[string]any{
			"sync_id":    prompt.SyncID,
			"session_id": prompt.SessionID,
			"content":    prompt.Content,
			"project":    prompt.Project,
			"created_at": prompt.CreatedAt,
		})
		if err != nil {
			continue
		}
		mutations = append(mutations, store.SyncMutation{
			Entity:    store.SyncEntityPrompt,
			EntityKey: strings.TrimSpace(prompt.SyncID),
			Op:        store.SyncOpUpsert,
			Payload:   string(payload),
		})
	}
	return mutations
}

func estimateMutationImportResult(chunk ChunkData) *store.ImportResult {
	mutations := effectiveMutationsForImport(chunk)
	res := &store.ImportResult{}
	for _, mutation := range mutations {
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

func effectiveMutationsForImport(chunk ChunkData) []store.SyncMutation {
	mutations := buildImportMutations(chunk)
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
