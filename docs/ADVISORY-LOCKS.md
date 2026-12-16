# Advisory lock migration

RecallDock now takes an exclusive OS lock on each of the files below. Releasing the lock or exiting the process frees the lock and leaves the file in place. Keep the files in place during normal operation so every writer opens the same file.

| Writer | Lock file |
| --- | --- |
| Gateway registry | `<registry path>.lock`. Defaults to `~/.recalldock/gateway.json.lock` on Linux and `%LOCALAPPDATA%\RecallDock\gateway.json.lock` on Windows. |
| Markdown Work checkpoint | `<project root>/.recalldock/work/<lane>/.checkpoint.lock` |
| Project binding | `<project root>/.recalldock/.binding.lock` |
| Obsidian export | `<vault>/recalldock/.export.lock` |

The upgrade requires downtime. A legacy writer uses `O_EXCL` to create the file, so a new process can take the advisory lock while that legacy writer is still writing. The legacy writer can then remove the path on exit, allowing another writer to lock a newly created file at the same path. An existing lock file makes `O_EXCL` report “file exists” even after the advisory lock has been released, so every legacy write attempt fails.

## Upgrade

1. Stop **all** old RecallDock processes before switching versions. Close or stop any CLI jobs, API servers, MCP gateways, Obsidian export watchers, host hooks and scheduled jobs that use the old runtime. Disable anything that can restart them during the upgrade.
2. Verify the shutdown in the OS process list and check each configured launcher for the executable it runs. On Linux/BSD, use `ps -axo pid,comm,args`. On Windows, use the Task Manager Details tab or `Get-CimInstance Win32_Process` in PowerShell. Include renamed executables, older Engram entry points and any running process that was launched before the switch.
3. Run the new binary's preflight with the same registry, project and vault paths used by the writers. Repeat for each registry, exact project root or worktree, and vault in use. Keep regular leftover markers from a stopped legacy process. The new binary can reuse them.

   ```sh
   /absolute/new-release/runtime/recalldock doctor locks --root /absolute/project --vault /absolute/vault --registry /absolute/gateway.json
   ```

   When `--root` is omitted, the command resolves upward from the current directory to the nearest enclosing project `.recalldock` directory (stopping before `$HOME` and any enclosing Git repository boundary) and checks its binding and Markdown checkpoint lanes; pass `--root` to inspect an exact directory. Supply `--vault` to check an Obsidian export. The registry uses the same selection as `recalldock gateway`. An explicit `--registry` takes precedence over `RECALLDOCK_GATEWAY_REGISTRY` and the platform default.

   - `[idle]` means the command acquired and released the advisory lock. The file stays on disk. Use the process list to confirm that the old writers are stopped, since a legacy writer never takes an advisory lock.
   - `[held]` means an advisory lock was active at the time of the check. Keep the file in place and wait for its writer to stop before rechecking.
   - `[unverified]` means the path could not be checked. Review the reported error before proceeding.

   The command leaves absent files absent and exits with code 1 for held or unverified paths. Its results apply to the selected paths at the time of the probe.
4. Switch every launcher, host configuration and scheduled job that shares these paths to the new binary before resuming any writers. Once new writers have run, starting an old writer requires the offline rollback below.

## Roll back to create-only locks

1. Stop **all** RecallDock processes and keep their launchers and schedules paused. Confirm that the shutdown includes any old processes already present.
2. With the new binary, run `recalldock doctor locks` again for every affected registry, root and vault. Resolve any held or unverified paths while the rollout is stopped.
3. With all writers stopped, remove or move aside only the exact lock files in the table for every affected location and lane. Keep the registry JSON, checkpoints, project metadata, vault notes and databases in place.
4. Restore the old runtime and all relevant host entry points using the normal installation rollback, then restart the old processes once the retained files are cleared. Check the target release's database compatibility separately. [Linux installation and rollback](INSTALLATION.md) · [Windows installation and rollback](WINDOWS.md)
