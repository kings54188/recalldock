package sync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"recalldock.local/recalldock/internal/cloud/chunkcodec"
	"recalldock.local/recalldock/internal/store"
)

var (
	storeExportData           = func(s *store.Store) (*store.ExportData, error) { return s.Export() }
	storeExportDataForProject = func(s *store.Store, project string) (*store.ExportData, error) { return s.ExportProject(project) }
	storeExportRelations      = func(s *store.Store, project string) ([]store.SyncMutation, error) {
		return s.ExportRelationMutations(project)
	}
	storeExportDependencies = func(s *store.Store, project string) ([]store.SyncMutation, error) {
		return s.ExportDependencyMutations(project)
	}
	storeExportResourceDependencies = func(s *store.Store, project string) ([]store.SyncMutation, error) {
		return s.ExportResourceDependencyMutations(project)
	}
	storeListMutationsAfterSeq = func(s *store.Store, targetKey string, afterSeq int64, limit int) ([]store.SyncMutation, error) {
		return s.ListPendingSyncMutationsAfterSeq(targetKey, afterSeq, limit)
	}
	storeAckMutationSeq = func(s *store.Store, targetKey string, seqs []int64) error {
		return s.AckSyncMutationSeqs(targetKey, seqs)
	}
)

// ─── Export (DB → chunks) ────────────────────────────────────────────────────

// Export creates a new chunk with memories not yet in any chunk.
// It reads the manifest to know what's already exported, then creates
// a new chunk with only the new data.
func (sy *Syncer) Export(createdBy string, project string) (*SyncResult, error) {
	project, _ = store.NormalizeProject(project)
	if err := sy.ensureCloudPreflight(project); err != nil {
		return nil, err
	}

	// Pre-flight: ensure the sync directory structure exists for filesystem transports.
	// This preserves the original error ordering where "create chunks dir" was the
	// first check in Export, before manifest reading.
	if sy.syncDir != "" {
		chunksDir := filepath.Join(sy.syncDir, "chunks")
		if err := os.MkdirAll(chunksDir, 0755); err != nil {
			return nil, fmt.Errorf("create chunks dir: %w", err)
		}
	}

	// Read current manifest (or create empty one)
	manifest, err := sy.readManifest()
	if err != nil {
		return nil, err
	}

	chunkTargetKey := sy.chunkTrackingTargetKey(project)

	// Get chunk IDs already recorded locally.
	locallySyncedChunks, err := storeGetSynced(sy.store, chunkTargetKey)
	if err != nil {
		return nil, fmt.Errorf("get synced chunks: %w", err)
	}
	knownChunks := make(map[string]bool, len(locallySyncedChunks))
	for chunkID, ok := range locallySyncedChunks {
		if ok {
			knownChunks[chunkID] = true
		}
	}

	// Also consider chunks in the manifest as known
	for _, c := range manifest.Chunks {
		knownChunks[c.ID] = true
	}

	// Export data from DB (project-scoped in cloud mode/project syncs to avoid global dumps)
	var data *store.ExportData
	if strings.TrimSpace(project) != "" {
		data, err = storeExportDataForProject(sy.store, project)
	} else {
		data, err = storeExportData(sy.store)
	}
	if err != nil {
		return nil, fmt.Errorf("export data: %w", err)
	}
	chunk := &ChunkData{}
	mutationSeqs := []int64{}
	if sy.cloudMode {
		chunk, mutationSeqs, err = sy.filterByPendingMutations(data, project)
		if err != nil {
			return nil, fmt.Errorf("build mutation-backed export: %w", err)
		}
	} else {
		relationMutations, err := storeExportRelations(sy.store, project)
		if err != nil {
			return nil, fmt.Errorf("export relations: %w", err)
		}
		dependencyMutations, err := storeExportDependencies(sy.store, project)
		if err != nil {
			return nil, fmt.Errorf("export dependencies: %w", err)
		}
		resourceDependencyMutations, err := storeExportResourceDependencies(sy.store, project)
		if err != nil {
			return nil, fmt.Errorf("export resource dependencies: %w", err)
		}

		deletionMutations, err := sy.store.ExportDeletionMutations(project)
		if err != nil {
			return nil, fmt.Errorf("export deletions: %w", err)
		}
		exported, err := sy.exportedChunkKeys(manifest)
		if err != nil {
			return nil, fmt.Errorf("scan exported chunks: %w", err)
		}
		chunk = filterExportedData(data, exported)
		chunk.Mutations = filterRelationMutationsForExport(relationMutations, exported)
		chunk.Mutations = append(chunk.Mutations, filterRelationMutationsForExport(dependencyMutations, exported)...)
		chunk.Mutations = append(chunk.Mutations, filterRelationMutationsForExport(resourceDependencyMutations, exported)...)
		for _, mutation := range deletionMutations {
			if exported[mutationIdentityKey(mutation)] != exportedMutationKey(mutation) {
				chunk.Mutations = append(chunk.Mutations, mutation)
			}
		}
	}

	// Nothing new to export
	if len(chunk.Sessions) == 0 && len(chunk.Observations) == 0 && len(chunk.Prompts) == 0 && len(chunk.Mutations) == 0 {
		if sy.cloudMode && len(mutationSeqs) > 0 {
			if err := storeAckMutationSeq(sy.store, store.DefaultSyncTargetKey, mutationSeqs); err != nil {
				return nil, fmt.Errorf("ack synced mutations: %w", err)
			}
		}
		return &SyncResult{IsEmpty: true}, nil
	}

	var chunkJSON []byte
	var chunkID string
	stream, streamed := sy.transport.(streamingChunkTransport)
	streamed = streamed && !sy.cloudMode
	if streamed {
		hash := sha256.New()
		bounded := &chunkHashLimitWriter{w: hash, hash: io.Discard}
		if err := writeChunkJSON(bounded, chunk); err != nil {
			return nil, fmt.Errorf("marshal chunk: %w", err)
		}
		chunkID = fmt.Sprintf("%x", hash.Sum(nil))[:8]
	}
	if !streamed {
		chunkJSON, err = jsonMarshalChunk(chunk)
		if err != nil {
			return nil, fmt.Errorf("marshal chunk: %w", err)
		}
		if err := checkJSONSize(chunkJSON); err != nil {
			return nil, fmt.Errorf("marshal chunk: %w", err)
		}
		if sy.cloudMode {
			projectName := strings.TrimSpace(project)
			if projectName == "" {
				projectName = sy.project
			}
			projectName, _ = store.NormalizeProject(projectName)
			chunkJSON, err = chunkcodec.CanonicalizeForProject(chunkJSON, projectName)
			if err != nil {
				return nil, fmt.Errorf("canonicalize cloud chunk: %w", err)
			}
		}

		if err := checkJSONSize(chunkJSON); err != nil {
			return nil, fmt.Errorf("write chunk: %w", err)
		}
		// Generate chunk ID from content hash
		chunkID = chunkcodec.ChunkID(chunkJSON)

	}
	// Check if this exact chunk already exists
	if _, exists := knownChunks[chunkID]; exists {
		if !locallySyncedChunks[chunkID] {
			if err := storeRecordSynced(sy.store, chunkTargetKey, chunkID); err != nil {
				return nil, fmt.Errorf("reconcile synced chunk %s: %w", chunkID, err)
			}
		}
		if sy.cloudMode && len(mutationSeqs) > 0 {
			if err := storeAckMutationSeq(sy.store, store.DefaultSyncTargetKey, mutationSeqs); err != nil {
				return nil, fmt.Errorf("ack synced mutations: %w", err)
			}
		}
		return &SyncResult{IsEmpty: true}, nil
	}

	// Build manifest entry
	entry := ChunkEntry{
		ID:        chunkID,
		CreatedBy: createdBy,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Sessions:  len(chunk.Sessions),
		Memories:  len(chunk.Observations),
		Prompts:   len(chunk.Prompts),
	}

	// Write chunk via transport
	if streamed {
		err = stream.WriteChunkStream(chunkID, func(w io.Writer) error { return writeChunkJSON(w, chunk) }, entry)
	} else {
		err = sy.transport.WriteChunk(chunkID, chunkJSON, entry)
	}
	if err != nil {
		return nil, fmt.Errorf("write chunk: %w", err)
	}

	// Update manifest
	manifest.Chunks = append(manifest.Chunks, entry)

	if err := sy.writeManifest(manifest); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}

	// Record this chunk as synced in the local DB
	if err := storeRecordSynced(sy.store, chunkTargetKey, chunkID); err != nil {
		return nil, fmt.Errorf("record synced chunk: %w", err)
	}
	if sy.cloudMode && len(mutationSeqs) > 0 {
		if err := storeAckMutationSeq(sy.store, store.DefaultSyncTargetKey, mutationSeqs); err != nil {
			return nil, fmt.Errorf("ack synced mutations: %w", err)
		}
	}

	return &SyncResult{
		ChunkID:              chunkID,
		SessionsExported:     len(chunk.Sessions),
		ObservationsExported: len(chunk.Observations),
		PromptsExported:      len(chunk.Prompts),
		MutationsExported:    len(chunk.Mutations),
	}, nil
}

func exportedDataKey(value any) string {
	buf := jsonBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	err := json.NewEncoder(buf).Encode(value)
	var sum [sha256.Size]byte
	if err == nil {
		raw := buf.Bytes()
		if len(raw) > 0 && raw[len(raw)-1] == '\n' {
			raw = raw[:len(raw)-1]
		}
		sum = sha256.Sum256(raw)
	} else {
		sum = sha256.Sum256(nil)
	}
	if buf.Cap() <= maxPooledJSONBufSize {
		buf.Reset()
		jsonBufPool.Put(buf)
	}
	return hex.EncodeToString(sum[:])
}

func exportedEntityKey(entity, id string) string {
	return "data:" + entity + ":" + strings.TrimSpace(id)
}

func exportedMutationKey(mutation store.SyncMutation) string {
	state := struct {
		Op         string
		Payload    string
		Project    string
		OccurredAt string
	}{mutation.Op, mutation.Payload, mutation.Project, normalizeTime(mutation.OccurredAt)}
	return exportedDataKey(state)
}

func exportedObservationKey(observation store.Observation) string {
	observation.ID = 0
	// These fields are local-only and absent from syncObservationPayload.
	observation.ReviewAfter, observation.LastRecallAt = nil, nil
	observation.RecallCount, observation.Pinned = 0, false
	return exportedDataKey(observation)
}

func filterExportedData(chunk *store.ExportData, exported map[string]string) *ChunkData {
	filtered := &ChunkData{}
	for _, session := range chunk.Sessions {
		prev, ok := exported[exportedEntityKey(store.SyncEntitySession, session.ID)]
		if !ok || prev != exportedDataKey(session) {
			filtered.Sessions = append(filtered.Sessions, session)
		}
	}
	for _, observation := range chunk.Observations {
		prev, ok := exported[exportedEntityKey(store.SyncEntityObservation, observation.SyncID)]
		if !ok || prev != exportedObservationKey(observation) {
			filtered.Observations = append(filtered.Observations, observation)
		}
	}
	for _, prompt := range chunk.Prompts {
		prev, ok := exported[exportedEntityKey(store.SyncEntityPrompt, prompt.SyncID)]
		if !ok {
			filtered.Prompts = append(filtered.Prompts, prompt)
			continue
		}
		state := prompt
		state.ID = 0
		if prev != exportedDataKey(state) {
			filtered.Prompts = append(filtered.Prompts, prompt)
		}
	}
	return filtered
}

func (sy *Syncer) exportedChunkKeys(m *Manifest) (map[string]string, error) {
	keys := make(map[string]string)
	for _, entry := range m.Chunks {
		chunk, err := sy.readChunkData(entry.ID)
		if err != nil {
			if errors.Is(err, ErrChunkNotFound) {
				continue
			}
			return nil, fmt.Errorf("read chunk %s: %w", entry.ID, err)
		}
		for _, session := range chunk.Sessions {
			keys[exportedEntityKey(store.SyncEntitySession, session.ID)] = exportedDataKey(session)
		}
		for _, observation := range chunk.Observations {
			keys[exportedEntityKey(store.SyncEntityObservation, observation.SyncID)] = exportedObservationKey(observation)
		}
		for _, prompt := range chunk.Prompts {
			prompt.ID = 0
			keys[exportedEntityKey(store.SyncEntityPrompt, prompt.SyncID)] = exportedDataKey(prompt)
		}
		for _, mutation := range chunk.Mutations {
			keys[mutationIdentityKey(mutation)] = exportedMutationKey(mutation)
		}
	}
	return keys, nil
}

func filterRelationMutationsForExport(mutations []store.SyncMutation, exported map[string]string) []store.SyncMutation {
	filtered := make([]store.SyncMutation, 0, len(mutations))
	for _, mutation := range mutations {
		prev, ok := exported[mutationIdentityKey(mutation)]
		if !ok || prev != exportedMutationKey(mutation) {
			filtered = append(filtered, mutation)
		}
	}
	return filtered
}

func filterByProject(data *store.ExportData, project string) *store.ExportData {
	targetProject, _ := store.NormalizeProject(project)
	result := &store.ExportData{
		Version:    data.Version,
		ExportedAt: data.ExportedAt,
	}

	// Step 1: index sessions that match by their own project
	sessionIDs := make(map[string]bool)
	for _, s := range data.Sessions {
		sessionProject, _ := store.NormalizeProject(s.Project)
		if sessionProject == targetProject {
			sessionIDs[s.ID] = true
		}
	}

	// Step 2: observations — match by own project OR by session
	referencedSessionIDs := make(map[string]bool)
	for _, o := range data.Observations {
		match := sessionIDs[o.SessionID]
		if !match && o.Project != nil {
			observationProject, _ := store.NormalizeProject(*o.Project)
			if observationProject == targetProject {
				match = true
			}
		}
		if match {
			result.Observations = append(result.Observations, o)
			referencedSessionIDs[o.SessionID] = true
		}
	}

	// Step 3: prompts — match by own project OR by session
	for _, p := range data.Prompts {
		match := sessionIDs[p.SessionID]
		if !match {
			promptProject, _ := store.NormalizeProject(p.Project)
			if promptProject == targetProject {
				match = true
			}
		}
		if match {
			result.Prompts = append(result.Prompts, p)
			referencedSessionIDs[p.SessionID] = true
		}
	}

	// Step 4: include sessions that matched directly or are referenced by included entities
	for _, s := range data.Sessions {
		if sessionIDs[s.ID] || referencedSessionIDs[s.ID] {
			result.Sessions = append(result.Sessions, s)
		}
	}

	return result
}

func (sy *Syncer) filterByPendingMutations(data *store.ExportData, project string) (*ChunkData, []int64, error) {
	project, _ = store.NormalizeProject(project)
	project = strings.TrimSpace(project)
	if project == "" {
		return &ChunkData{}, nil, nil
	}

	mutations, err := sy.listPendingMutationsForExport()
	if err != nil {
		return nil, nil, err
	}
	availableSessionIDs := make(map[string]struct{}, len(data.Sessions))
	sessionProjectByID := make(map[string]string, len(data.Sessions))
	availableObservationSyncIDs := make(map[string]struct{}, len(data.Observations))
	availablePromptSyncIDs := make(map[string]struct{}, len(data.Prompts))
	for _, session := range data.Sessions {
		availableSessionIDs[session.ID] = struct{}{}
		normalizedSessionProject, _ := store.NormalizeProject(session.Project)
		sessionProjectByID[session.ID] = strings.TrimSpace(normalizedSessionProject)
	}
	for _, observation := range data.Observations {
		availableObservationSyncIDs[observation.SyncID] = struct{}{}
	}
	for _, prompt := range data.Prompts {
		availablePromptSyncIDs[prompt.SyncID] = struct{}{}
	}

	sessionKeys := make(map[string]struct{})
	observationSyncIDs := make(map[string]struct{})
	promptSyncIDs := make(map[string]struct{})
	seqs := make([]int64, 0, len(mutations))
	selectedMutations := make([]store.SyncMutation, 0, len(mutations))

	for _, mutation := range mutations {
		mutationProject := resolveMutationProject(mutation, sessionProjectByID)
		if mutationProject != project {
			if mutationProject != "" {
				continue
			}
			switch mutation.Entity {
			case store.SyncEntitySession:
				if _, ok := availableSessionIDs[mutation.EntityKey]; !ok {
					continue
				}
			case store.SyncEntityObservation:
				if _, ok := availableObservationSyncIDs[mutation.EntityKey]; !ok {
					continue
				}
			case store.SyncEntityPrompt:
				if _, ok := availablePromptSyncIDs[mutation.EntityKey]; !ok {
					continue
				}
			default:
				continue
			}
		}
		seqs = append(seqs, mutation.Seq)
		selectedMutations = append(selectedMutations, mutation)
		switch mutation.Entity {
		case store.SyncEntitySession:
			sessionKeys[mutation.EntityKey] = struct{}{}
		case store.SyncEntityObservation:
			observationSyncIDs[mutation.EntityKey] = struct{}{}
		case store.SyncEntityPrompt:
			promptSyncIDs[mutation.EntityKey] = struct{}{}
		}
	}

	chunk := &ChunkData{}
	if len(seqs) == 0 {
		return chunk, nil, nil
	}

	referencedSessionIDs := make(map[string]struct{})
	for _, observation := range data.Observations {
		if _, ok := observationSyncIDs[observation.SyncID]; !ok {
			continue
		}
		chunk.Observations = append(chunk.Observations, observation)
		referencedSessionIDs[observation.SessionID] = struct{}{}
	}

	for _, prompt := range data.Prompts {
		if _, ok := promptSyncIDs[prompt.SyncID]; !ok {
			continue
		}
		chunk.Prompts = append(chunk.Prompts, prompt)
		referencedSessionIDs[prompt.SessionID] = struct{}{}
	}

	for _, session := range data.Sessions {
		if _, ok := sessionKeys[session.ID]; ok {
			chunk.Sessions = append(chunk.Sessions, session)
			continue
		}
		if _, ok := referencedSessionIDs[session.ID]; ok {
			chunk.Sessions = append(chunk.Sessions, session)
		}
	}
	chunk.Mutations = selectedMutations

	return chunk, seqs, nil
}

func (sy *Syncer) listPendingMutationsForExport() ([]store.SyncMutation, error) {
	const pageSize = 5000
	afterSeq := int64(0)
	mutations := make([]store.SyncMutation, 0, pageSize)

	for {
		batch, err := storeListMutationsAfterSeq(sy.store, store.DefaultSyncTargetKey, afterSeq, pageSize)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		mutations = append(mutations, batch...)
		lastSeq := batch[len(batch)-1].Seq
		if lastSeq <= afterSeq {
			return nil, fmt.Errorf("pending mutation pagination did not advance (after_seq=%d, last_seq=%d)", afterSeq, lastSeq)
		}
		afterSeq = lastSeq
		if len(batch) < pageSize {
			break
		}
	}

	return mutations, nil
}

func resolveMutationProject(mutation store.SyncMutation, sessionProjectByID map[string]string) string {
	mutationProject, _ := store.NormalizeProject(mutation.Project)
	mutationProject = strings.TrimSpace(mutationProject)
	if mutationProject != "" {
		return mutationProject
	}

	type payloadProject struct {
		Project   *string `json:"project"`
		SessionID string  `json:"session_id"`
	}
	var payload payloadProject
	if err := decodeSyncPayloadForProject([]byte(mutation.Payload), &payload); err != nil {
		return ""
	}
	if payload.Project != nil {
		if normalized, _ := store.NormalizeProject(strings.TrimSpace(*payload.Project)); strings.TrimSpace(normalized) != "" {
			return strings.TrimSpace(normalized)
		}
	}
	if normalized, _ := store.NormalizeProject(strings.TrimSpace(sessionProjectByID[strings.TrimSpace(payload.SessionID)])); strings.TrimSpace(normalized) != "" {
		return strings.TrimSpace(normalized)
	}
	return ""
}

// normalizeTime converts various time formats to a comparable string.
func normalizeTime(t string) string {
	// Try RFC3339 first
	if parsed, err := time.Parse(time.RFC3339, t); err == nil {
		return parsed.UTC().Format("2006-01-02 15:04:05")
	}
	// Already in "2006-01-02 15:04:05" format
	return strings.TrimSpace(t)
}
