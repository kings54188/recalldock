package diagnostic

import (
	"context"
	"path/filepath"

	"recalldock.local/recalldock/internal/privatefs"
)

const CheckStorePermissions = "store_permissions"

type StorePermissionsCheck struct{}

func (StorePermissionsCheck) Code() string { return CheckStorePermissions }

func (c StorePermissionsCheck) Run(ctx context.Context, scope Scope) (CheckResult, error) {
	_ = ctx
	dataDir := scope.Store.DataDirectory()
	findings := make([]Finding, 0, 3)

	checkTarget := func(target, path string, err error) {
		if err == nil {
			return
		}
		findings = append(findings, Finding{
			CheckID:              c.Code(),
			Severity:             SeverityError,
			ReasonCode:           "store_permissions_unsafe",
			Message:              err.Error(),
			Why:                  "Read-only diagnostics never modify file permissions; wide permissions or unsafe links on the data directory or SQLite files expose local memory state and break read-only work/gateway commands.",
			Evidence:             mustJSON(map[string]any{"target": target, "path": path, "error": err.Error()}),
			SafeNextStep:         "Set 0700 on the real data directory and 0600 on recalldock.db/operations.db (and WAL/SHM sidecars), or inspect any unexpected symlink/hardlink before retrying.",
			RequiresConfirmation: false,
		})
	}

	resolvedDir := dataDir
	if dir, err := privatefs.DataDir(dataDir, false); err != nil {
		checkTarget("data_dir", dataDir, err)
	} else {
		resolvedDir = dir
	}
	recallPath := filepath.Join(resolvedDir, "recalldock.db")
	checkTarget("recalldock.db", recallPath, privatefs.SQLiteFiles(recallPath, false))
	opsPath := filepath.Join(resolvedDir, "operations.db")
	checkTarget("operations.db", opsPath, privatefs.SQLiteFiles(opsPath, false))

	evidence := map[string]any{
		"data_dir":      resolvedDir,
		"recalldock_db": recallPath,
		"operations_db": opsPath,
	}
	return resultFromFindings(c.Code(), evidence, findings), nil
}
