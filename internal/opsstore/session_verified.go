package opsstore

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
)

type VerifiedOperation struct {
	Lane             string
	Generation       int64
	Goal             string
	Summary          string
	OpID             string
	InputFingerprint string
	Evidence         string
	CreatedAt        string
}

type sessionOpState struct {
	status string
	op     VerifiedOperation
}

func (s *Store) SessionVerifiedOperations(sessionID, host, root string) ([]VerifiedOperation, error) {
	return s.sessionVerifiedOperations(sessionID, host, root, false)
}

// SessionVerifiedOperationsIncludingEnded returns verified operations even if
// the host session row was already marked ended, e.g. when the MCP Gateway
// exited before the host fired SessionEnd. Callers must guard first-time
// collection so repeated SessionEnd events stay idempotent.
func (s *Store) SessionVerifiedOperationsIncludingEnded(sessionID, host, root string) ([]VerifiedOperation, error) {
	return s.sessionVerifiedOperations(sessionID, host, root, true)
}

func (s *Store) sessionVerifiedOperations(sessionID, host, root string, includeEnded bool) ([]VerifiedOperation, error) {
	if err := validateHostSessionID(sessionID, host); err != nil {
		return nil, err
	}
	root, identity, err := canonicalRoot(root)
	if err != nil {
		return nil, err
	}
	var storedHost, storedRoot, storedIdentity, startedAtRaw string
	var ended sql.NullString
	err = s.db.QueryRow("SELECT host,root,identity,started_at,ended_at FROM host_sessions WHERE id=?", sessionID).
		Scan(&storedHost, &storedRoot, &storedIdentity, &startedAtRaw, &ended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if storedHost != host || storedRoot != root || storedIdentity != identity {
		return nil, ErrHostSession
	}
	if ended.Valid && !includeEnded {
		return nil, nil
	}
	sessionStart, err := time.Parse(time.RFC3339Nano, startedAtRaw)
	if err != nil {
		return nil, nil
	}
	workspace, err := s.workspace(s.db, root, identity)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	rows, err := s.db.Query(`
		SELECT c.lane, c.generation, c.goal, c.body, `+s.writerSQL("c")+`, c.created_at, e.body
		FROM checkpoints c
		LEFT JOIN events e ON e.workspace=c.workspace AND e.lane=c.lane AND e.generation=c.generation
		WHERE c.workspace=?
		ORDER BY c.lane ASC, c.generation ASC`, workspace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var results []VerifiedOperation
	currentLane := ""
	seenMatched := false
	preVerified := map[string]string{}
	sessionOps := map[string]sessionOpState{}

	flushLane := func() {
		if len(sessionOps) == 0 {
			return
		}
		ids := make([]string, 0, len(sessionOps))
		for opID, st := range sessionOps {
			if st.status == "verified" && strings.TrimSpace(st.op.Evidence) != "" {
				ids = append(ids, opID)
			}
		}
		sort.Strings(ids)
		for _, opID := range ids {
			results = append(results, sessionOps[opID].op)
		}
	}

	for rows.Next() {
		var lane, goal, cpBody, createdAt string
		var generation int64
		var writerCol, eventBody sql.NullString
		if err := rows.Scan(&lane, &generation, &goal, &cpBody, &writerCol, &createdAt, &eventBody); err != nil {
			return nil, err
		}
		if lane != currentLane {
			flushLane()
			currentLane = lane
			seenMatched = false
			preVerified = map[string]string{}
			sessionOps = map[string]sessionOpState{}
		}
		writer, err := decodeWriter(writerCol)
		if err != nil {
			return nil, err
		}
		cpTime, timeErr := time.Parse(time.RFC3339Nano, createdAt)
		belongs := timeErr == nil && !cpTime.Before(sessionStart)
		if writer != nil {
			if writer.HostSessionID != "" {
				belongs = belongs && writer.HostSessionID == sessionID
			} else if writer.Host != "" {
				belongs = belongs && writer.Host == host
			}
		}
		if !belongs {
			if !seenMatched {
				var cp Checkpoint
				if err := json.Unmarshal([]byte(cpBody), &cp); err != nil {
					return nil, err
				}
				for _, op := range cp.Operations {
					if op.Status == "verified" {
						preVerified[op.ID] = op.InputFingerprint + "\x00" + op.Evidence
					} else {
						delete(preVerified, op.ID)
					}
				}
			}
			continue
		}

		seenMatched = true
		if eventBody.Valid {
			var record struct {
				Event Event `json:"event"`
			}
			if err := json.Unmarshal([]byte(eventBody.String), &record); err != nil {
				return nil, err
			}
			ev := record.Event
			if ev.Status == "verified" && strings.TrimSpace(ev.Evidence) != "" {
				sessionOps[ev.ID] = sessionOpState{
					status: ev.Status,
					op: VerifiedOperation{
						Lane:             lane,
						Generation:       generation,
						Goal:             goal,
						Summary:          ev.Summary,
						OpID:             ev.ID,
						InputFingerprint: ev.InputFingerprint,
						Evidence:         ev.Evidence,
						CreatedAt:        createdAt,
					},
				}
			} else {
				sessionOps[ev.ID] = sessionOpState{status: ev.Status}
				delete(preVerified, ev.ID)
			}
			continue
		}

		var cp Checkpoint
		if err := json.Unmarshal([]byte(cpBody), &cp); err != nil {
			return nil, err
		}
		for _, op := range cp.Operations {
			sig := op.InputFingerprint + "\x00" + op.Evidence
			if op.Status == "verified" && strings.TrimSpace(op.Evidence) != "" {
				prev, touched := sessionOps[op.ID]
				if !touched && preVerified[op.ID] == sig {
					continue
				}
				if touched && prev.status == "verified" && prev.op.InputFingerprint == op.InputFingerprint && prev.op.Evidence == op.Evidence {
					continue
				}
				sessionOps[op.ID] = sessionOpState{
					status: op.Status,
					op: VerifiedOperation{
						Lane:             lane,
						Generation:       generation,
						Goal:             cp.Goal,
						Summary:          cp.Summary,
						OpID:             op.ID,
						InputFingerprint: op.InputFingerprint,
						Evidence:         op.Evidence,
						CreatedAt:        createdAt,
					},
				}
			} else {
				if _, touched := sessionOps[op.ID]; touched {
					sessionOps[op.ID] = sessionOpState{status: op.Status}
				}
				delete(preVerified, op.ID)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	flushLane()
	return results, nil
}
