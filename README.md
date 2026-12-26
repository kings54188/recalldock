# RecallDock

![RecallDock banner](assets/branding/recalldock-banner.png)

[![CI](https://github.com/kings54188/recalldock/actions/workflows/ci.yml/badge.svg)](https://github.com/kings54188/recalldock/actions/workflows/ci.yml)
[![Latest Release](https://img.shields.io/github/v/release/kings54188/recalldock)](https://github.com/kings54188/recalldock/releases)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**RecallDock — Local memory and work continuity for AI coding agents.**

[English](README.md) | [简体中文](README.zh-CN.md) | [Installation](docs/INSTALLATION.md) | [Windows Guide](docs/WINDOWS.md) | [MCP Gateway Guide](docs/GATEWAY-MCP.md) | [Provenance](PROVENANCE.md)

RecallDock helps AI coding assistants remember verified project knowledge across sessions and resume active multi-step tasks when you start a new chat or switch between agents—all stored locally in SQLite without cloud accounts, raw transcript capture, or modifying your agent versions.

---

## Why Use RecallDock?

AI coding agents usually start every session with a blank slate:

1. They forget past architecture decisions, project conventions, and fixed bugs—so you repeat the same explanations.
2. They mix rough work-in-progress notes with durable facts, polluting future searches.
3. They dump every configured MCP tool schema into context at startup, consuming tokens before real work starts.
4. Switching from one agent (such as Codex) to another (such as Claude Code or Antigravity CLI) leaves your in-progress task behind.

RecallDock solves this locally in one Go binary backed by two independent SQLite databases.

---

## Core Capabilities

- **Long-Term Memory (`recalldock.db`)**: Stores filtered project decisions, conventions, and verified bugfixes so agents retrieve relevant facts on demand instead of guessing from raw chat history.
  - **Personal memory across projects (new in 0.3.28)**: Memories saved with `personal` scope are visible by default when you search from any project, so your own cross-project know-how follows you. `--scope project` still searches the current project only.
- **Memory maintenance**: `memory score` ranks a project's memories by recency and recall activity, `brief` writes a date-scoped Markdown summary, `timeline --project PROJECT` shows a chronological project view, `memory merge-suggestions --project PROJECT` offers read-only duplicate hints, and `projects health --project PROJECT` reports project-scoped health. `import` brings in ChatGPT/Claude JSON or Markdown exports as conversation memories, and `doctor --check memory_health` reports orphan links, explicit conflicts, and overdue reviews. See the [memory maintenance examples](examples/memory-maintenance.md).
- **Work Continuity (`operations.db`) & Zero-Token Snapshots**: Tracks your active goal, verified summary, next steps, and blockers per project directory and task lane. Supports **4-host zero-token breakpoint capture** (`recalldock work capture`) for Antigravity, DSH, Claude Code, and Codex, plus a silent Gateway sidecar (`auto_snapshot`) that overwrites a single dedicated slot without clobbering formal checkpoints, visible via `work_read(view="history")`.
- **Modular Runtime Guards**: Per-module, per-host, and per-project runtime toggles in `~/.recalldock/guards.json`, managed via `recalldock guards set` and inspected read-only via `recalldock doctor guards`—with no extra background daemons and no context injection into host transcripts. See [docs/GUARDS-V2.md](docs/GUARDS-V2.md).
- **Multi-Agent Support**: Works with **Codex**, **Claude Code**, **Antigravity CLI (`agy`)**, and **DSH (DeepSeek Harness)** through each tool's native MCP and plugin/hook configuration, without locking you into a specific LLM provider or altering official agent updates.
- **On-Demand MCP Gateway (`recalldock gateway serve`)**:
  - Exposes a **fixed set of 7 Gateway tools** (`tools_find`, `tools_describe`, `tools_call`, `tools_release`, `work_find`, `work_read`, `work_checkpoint`) so backend MCP tool definitions are loaded only when needed.
  - **7 is the Gateway interface tool count, NOT a limit on your MCP servers.** Up to **200 MCP backends** can be registered in the Gateway, alongside any host-direct MCP servers you keep enabled.
  - **Dynamic backend catalog (new in 0.3.29)**: The Gateway tells the host which backends are enabled in a summary of **≤900 bytes**—no backend processes started, no schemas dumped—so agents can discover the right tool immediately.
  - **MCP-first routing & balanced sampling (new in 0.3.30)**: Gateway instructions steer agents to `tools_find → tools_describe → tools_call` instead of ad-hoc shell workarounds, and representative tools are sampled in two buckets (query/read and action) so the useful tools surface within the byte budget, with no enabled backend left out.
  - **Read-only recursive grants (new in 0.4.0).** In strict mode, operators can opt a trusted tool into a directory tree while keeping the other strict checks. [Recursive grants](docs/RECURSIVE-GRANTS.md)
  - **Explicit control, no silent takeover**: Host-configured MCP servers remain separate from Gateway-registered backends until you inspect them (`recalldock gateway scan`) and register what you want (`recalldock gateway add`). See [docs/GATEWAY-MCP.md](docs/GATEWAY-MCP.md) for adding, removing, updating, and permissions.
- **Local & Safe**: Everything lives on your machine (`~/.recalldock` on Linux, `%LOCALAPPDATA%\RecallDock` on Windows). Projects require explicit directory binding, models cannot silently overwrite approved long-term knowledge, and installs always preview changes and save backups first.

---

## Supported Platforms & Agents

Release packages are built for **Linux (`x86_64` / `amd64`)** and **Windows (`x64` / `amd64` native — no WSL2 or admin rights required)**. macOS and ARM64 packages are not yet provided or verified.

| Agent Host | Linux (`amd64`) | Windows x64 (`amd64`) |
|---|---|---|
| **Codex** | Verified | Config & protocol verified |
| **Antigravity CLI (`agy`)** | Verified | Plugin & config verified |
| **Claude Code** | Partially verified | Config & protocol verified |
| **DSH** | Verified (core & workflows, with host session limits) | Unsupported / unverified |

A live interactive Windows session has not yet been run for Codex, Antigravity, or Claude Code. See [docs/HOST-ADAPTERS.md](docs/HOST-ADAPTERS.md) for what each host reads and preserves, and for each host's current limits.

---

## Download & Quick Install

> This source tree is version `0.5.13`. For the corresponding Linux and Windows packages, see [GitHub Releases](https://github.com/kings54188/recalldock/releases/tag/v0.5.13).

> **Upgrading from 0.3.x requires downtime.** Stop all RecallDock processes before switching to the new advisory locks. Follow the preflight and rollback steps in the [lock migration guide](docs/ADVISORY-LOCKS.md).

### Linux (`x86_64` / `amd64`)

1. Download `recalldock_0.5.13_linux_amd64.tar.gz` and `checksums.txt`, then verify:
   ```sh
   sha256sum -c checksums.txt --ignore-missing
   ```
2. Extract to a permanent versioned directory (do not delete this directory later):
   ```sh
   mkdir -p ~/.local/share/recalldock/releases
   tar -xzf recalldock_0.5.13_linux_amd64.tar.gz -C ~/.local/share/recalldock/releases
   mv ~/.local/share/recalldock/releases/recalldock_0.5.13_linux_amd64 ~/.local/share/recalldock/releases/0.5.13
   ```
3. Run the guided installer (auto-detects your release path, home directory, and installed hosts, shows every change and automatic backup path, and asks `[y/N]` before modifying anything):
   ```sh
   python3 ~/.local/share/recalldock/releases/0.5.13/tools/install-local.py --interactive
   ```
   Verify with `recalldock version`. For scripted non-interactive install, custom `--host` flags, upgrade, and rollback options, see [docs/INSTALLATION.md](docs/INSTALLATION.md).

### Windows (`x64` / `amd64` Native — No WSL2 or Admin Required)

1. Download `recalldock_0.5.13_windows_amd64.zip` and `checksums.txt`, then verify the SHA256 in PowerShell.
   ```powershell
   $zip = "recalldock_0.5.13_windows_amd64.zip"
   $actual = (Get-FileHash .\$zip -Algorithm SHA256).Hash.ToLower()
   $expected = ((Select-String -Path .\checksums.txt -Pattern "\b$([regex]::Escape($zip))$").Line -split '\s+')[0].ToLower()
   if ($actual -eq $expected) { "OK: SHA256 matches ($actual)" } else { throw "SHA256 mismatch: $actual != $expected" }
   ```
2. Extract the ZIP to a local folder, then run the guided user-level installer:
   ```powershell
   powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\tools\install-windows.ps1 -Interactive
   ```
   It previews changes, saves a private backup under `%LOCALAPPDATA%\RecallDock\install-backups\`, installs `%LOCALAPPDATA%\RecallDock\bin\recalldock.exe`, and updates only RecallDock entries after your confirmation.

> **Unsigned Binary Notice**: `recalldock.exe` is currently unsigned, so Windows SmartScreen may show a warning on first launch. Verify the SHA256 hash against official `checksums.txt` (step 1 above) rather than disabling Windows security protections. See [docs/WINDOWS.md](docs/WINDOWS.md) for PowerShell 5.1/7 notes and PATH setup.

### Build from Source (Go 1.26.12+)

```sh
git clone https://github.com/kings54188/recalldock.git
cd recalldock
go test -count=1 ./...
go build -trimpath -ldflags='-s -w -X main.version=dev' -o /tmp/recalldock ./cmd/recalldock
```

---

## Simplest Quickstart

### A 3-minute memory demo (Linux / Bash)

This walkthrough creates a local demo project, saves one verified decision, then searches it. It uses the normal RecallDock data directory. For a disposable run with a new HOME and data directory, copy the [isolated walkthrough](examples/quickstart.md) instead. Run once per demo data directory; repeat edits to an existing topic require `memory update`.

```sh
mkdir -p ~/recalldock-demo
cd ~/recalldock-demo
recalldock save "Keep migrations reversible" "Before changing a schema, take a backup and keep a rollback path." --project docs-demo --type decision --topic demo/migrations
recalldock search "schema backup rollback" --project docs-demo
```

The explicit `docs-demo` alias scopes this operator CLI demo without creating a directory binding. For a real project, use the registered project and binding steps below. Continue with [MCP host setup](docs/MCP-SETUP.md) to connect an agent, or see [examples/](examples/) for copyable configs and workflows.

For scoring and summarizing a project's memories, checking memory health, or importing an assistant export, see [Memory maintenance](examples/memory-maintenance.md). Imports retain conversation text in the local memory database and create global-scope memories; review the source export before importing.

### Linux (Bash)

```sh
# 1. Create a folder, register a project, capture its real ID, and bind the folder
PROJECT_DIR="$HOME/recalldock-demo"
mkdir -p "$PROJECT_DIR"
PROJECT_ID=$(recalldock projects create --name "my-app" --json | python3 -c "import json, sys; print(json.load(sys.stdin)['id'])")
recalldock projects bind "$PROJECT_ID" --directory "$PROJECT_DIR"

# 2. Save and search project knowledge from your terminal
cd "$PROJECT_DIR"
recalldock save "Backup before schema changes" "Always run recalldock backup --json before upgrading." \
  --type decision --topic ops/backup
recalldock search "schema changes"

# 3. Inspect active Work tasks and preview zero-token breakpoint snapshot
recalldock work find --root "$PROJECT_DIR"
recalldock work capture --dry-run

# 4. Inspect runtime guards status and toggle silent auto_snapshot if needed
recalldock doctor guards
recalldock guards set auto_snapshot off   # or: on

# 5. Inspect host MCP configs vs Gateway-registered MCPs (read-only, never prints secrets)
recalldock gateway scan
recalldock gateway list
```

### Windows (PowerShell)

```powershell
# 1. Create a folder, register a project, capture its real ID, and bind the folder
$ProjectDir = Join-Path $env:USERPROFILE "recalldock-demo"
New-Item -ItemType Directory -Force -Path $ProjectDir | Out-Null
$ProjectId = (recalldock projects create --name "my-app" --json | ConvertFrom-Json).id
recalldock projects bind $ProjectId --directory $ProjectDir

# 2. Save and search project knowledge from PowerShell
Set-Location $ProjectDir
recalldock save "Backup before schema changes" "Always run recalldock backup --json before upgrading." `
  --type decision --topic ops/backup
recalldock search "schema changes"

# 3. Inspect active Work tasks and preview zero-token breakpoint snapshot
recalldock work find --root $ProjectDir
recalldock work capture --dry-run

# 4. Inspect runtime guards status and toggle silent auto_snapshot if needed
recalldock doctor guards
recalldock guards set auto_snapshot off   # or: on

# 5. Inspect host MCP configs vs Gateway-registered MCPs (read-only, never prints secrets)
recalldock gateway scan
recalldock gateway list
```

---

## Managing MCP Servers (Gateway vs. Host Direct)

RecallDock distinguishes three layers cleanly:
1. **The 7 Gateway Tools**: fixed tool interface exposed to your agent (`tools_find`, `tools_describe`, `tools_call`, `tools_release`, `work_find`, `work_read`, `work_checkpoint`).
2. **Gateway-Registered MCP Backends** (`gateway.json`): up to **200** external MCP servers you explicitly register with `recalldock gateway add`, inspect with `recalldock gateway list`, discover with `recalldock gateway discover`, or remove with `recalldock gateway remove`.
3. **Host-Direct MCP Servers**: MCP entries configured directly in Codex, Claude Code, or Antigravity.

Adding or removing a server in `gateway.json` takes effect live on `tools_find` / `tools_call` without restarting an active Gateway process, while changes to host-direct MCP configs still follow each host's normal session reload rules. For full add/remove/modify instructions and permission modes (`agent` vs `strict`), read [docs/GATEWAY-MCP.md](docs/GATEWAY-MCP.md).

---

## Local Data, Backups, Upgrade & Uninstall

| Platform | Default Data Directory | Main Files | Override Env Vars |
|---|---|---|---|
| **Linux** | `~/.recalldock` | `recalldock.db`, `operations.db`, `gateway.json`, `backups/`, `operations-backups/` | `RECALLDOCK_DATA_DIR`, `RECALLDOCK_GATEWAY_REGISTRY` |
| **Windows** | `%LOCALAPPDATA%\RecallDock` | `recalldock.db`, `operations.db`, `gateway.json`, `backups/`, `operations-backups/`, `bin\recalldock.exe` | `RECALLDOCK_DATA_DIR`, `RECALLDOCK_GATEWAY_REGISTRY` |

> **WSL2 Warning**: Do not point native Windows `recalldock.exe` and WSL2 Linux `recalldock` at the same SQLite database file concurrently. Keep `%LOCALAPPDATA%\RecallDock` and `~/.recalldock` separate.

- **Back up both databases before upgrading**: `recalldock backup --json` and `recalldock work backup`.
- **Protected rollback & safe uninstall**: Rolling back or uninstalling only reverts RecallDock binaries/managed config entries and **always preserves** your `recalldock.db` and `operations.db` databases unless you delete them manually. Rollback refuses to overwrite files you edited after installation. See [docs/INSTALLATION.md](docs/INSTALLATION.md) and [docs/WINDOWS.md](docs/WINDOWS.md).

---

## Code Signing Policy

**RecallDock does not sign its Windows binaries**, and it does not currently hold or seek a code-signing certificate. Windows may therefore show an unknown publisher and SmartScreen may warn on first launch—this is expected for an unsigned binary, not a sign of tampering.

Integrity is checked with SHA256 instead: download only from [GitHub Releases](https://github.com/kings54188/recalldock/releases), verify your package against the release `checksums.txt` (see the Windows install step above), and do not disable Defender or SmartScreen to get past the warning. Note that `checksums.txt` is served from the same place as the package, so it is a corruption check, not independent proof of who built it—build from a tagged commit if you need that.

Full details: [docs/WINDOWS.md](docs/WINDOWS.md) and [SECURITY.md](SECURITY.md).

### Privacy

See [Privacy & Network Behaviour](docs/PRIVACY.md). In short: this program does not transfer any information to other networked systems unless specifically requested by the user or the person installing or operating it.

---

## Documentation

- [Installation, Upgrade & Rollback (Linux)](docs/INSTALLATION.md)
- [Windows Native Guide](docs/WINDOWS.md)
- [Managing MCP Servers with the Gateway](docs/GATEWAY-MCP.md)
- [Connect Codex, Claude Code, Antigravity CLI, and DSH](docs/MCP-SETUP.md)
- [FAQ](docs/FAQ.md)
- [Copyable examples](examples/)
- [CLI Quickstart & Daily Usage](docs/LOCAL-QUICKSTART.md)
- [Host Adapters & Compatibility Boundaries](docs/HOST-ADAPTERS.md)
- [Runtime Guards Design & Boundaries](docs/GUARDS-V2.md)
- [Security Boundaries](SECURITY.md) | [Gateway Security Model](docs/GATEWAY-AUTH.md)
- [Privacy & Network Behaviour](docs/PRIVACY.md)
- [Contributing](CONTRIBUTING.md)

---

## License

RecallDock is open-source software licensed under the MIT License. See [LICENSE](LICENSE).
