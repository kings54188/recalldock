package opsstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// BUG-12 (item 3): ReadInput schema decoding errors should report the offending
// unknown field name instead of returning a bare "invalid input JSON schema".
func TestBug12_ReadInputUnknownFieldReportsFieldName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	payload := `{"goal":"test","status":"active","unknown_extra_field":true}`
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var cp Checkpoint
	err := ReadInput(path, &cp)
	if err == nil {
		t.Fatal("expected error for unknown JSON field, got nil")
	}
	if !strings.Contains(err.Error(), "unknown_extra_field") {
		t.Fatalf("ReadInput error %q does not identify offending field \"unknown_extra_field\"", err.Error())
	}
}
