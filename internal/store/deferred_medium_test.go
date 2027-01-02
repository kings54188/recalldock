package store

import (
	"database/sql"
	"errors"
	"testing"
)

func TestListDeferredOffsetWithoutLimit(t *testing.T) {
	s := newTestStore(t)
	validPayload := `{"relation_type":"conflicts_with","source_id":"obs-aaa","target_id":"obs-bbb"}`
	seedDeferredRow(t, s, "def-offset-1", "relation", validPayload, 0, "deferred")
	seedDeferredRow(t, s, "def-offset-2", "relation", validPayload, 0, "deferred")
	seedDeferredRow(t, s, "def-offset-3", "relation", validPayload, 0, "deferred")

	rows, err := s.ListDeferred(ListDeferredOptions{Offset: 1})
	if err != nil {
		t.Fatalf("ListDeferred offset-only: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("ListDeferred offset-only returned %d rows, want 2", len(rows))
	}
}

func TestReplayDeferredKeepsTransientLockErrorDeferred(t *testing.T) {
	s := newTestStore(t)
	payload := `{"relation_type":"conflicts_with","source_id":"obs-aaa","target_id":"obs-bbb"}`
	seedDeferredRow(t, s, "def-transient", "relation", payload, 0, "deferred")

	original := s.hooks.beginTx
	s.hooks.beginTx = func(*sql.DB) (*sql.Tx, error) {
		return nil, errors.New("SQLITE_BUSY: database is locked")
	}
	defer func() { s.hooks.beginTx = original }()

	res, err := s.ReplayDeferred()
	if err != nil {
		t.Fatalf("ReplayDeferred: %v", err)
	}
	if res.Retried != 1 || res.Failed != 1 || res.Dead != 0 {
		t.Fatalf("ReplayDeferred result = %+v, want Retried=1 Failed=1 Dead=0", res)
	}
	row, err := s.GetDeferred("def-transient")
	if err != nil {
		t.Fatalf("GetDeferred: %v", err)
	}
	if row.ApplyStatus != "deferred" || row.RetryCount != 1 {
		t.Fatalf("transient lock error row = status %q retry %d, want deferred/1", row.ApplyStatus, row.RetryCount)
	}
}

func TestReplayDeferredStillMarksInvalidPayloadDead(t *testing.T) {
	s := newTestStore(t)
	seedDeferredRow(t, s, "def-invalid", "relation", `{"relation_type":"conflicts_with"}`, 0, "deferred")

	res, err := s.ReplayDeferred()
	if err != nil {
		t.Fatalf("ReplayDeferred: %v", err)
	}
	if res.Retried != 1 || res.Dead != 1 {
		t.Fatalf("ReplayDeferred result = %+v, want Retried=1 Dead=1", res)
	}
	row, err := s.GetDeferred("def-invalid")
	if err != nil {
		t.Fatalf("GetDeferred: %v", err)
	}
	if row.ApplyStatus != "dead" {
		t.Fatalf("invalid payload status = %q, want dead", row.ApplyStatus)
	}
}
