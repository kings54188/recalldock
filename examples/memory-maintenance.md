# Memory maintenance examples

These commands use an existing project identity or alias. `memory score` and `brief` require `--project`; both read the memory database without modifying it. `brief --output` writes a Markdown file.

## Rank project memories

```sh
recalldock memory score --project my-app --limit 20
recalldock memory score --project my-app --limit 10 --json
```

The score is a bounded ordering hint from 0 to 100: 65% freshness with a 90-day half-life and 35% logarithmic recall count, with pinned memories given a minimum score of 90. It does not change memory state and is not a confidence or truth score.

## Write a project brief

```sh
recalldock brief --project my-app --since 2026-01-01 --until 2026-02-01 --output /tmp/my-app-brief.md
```

Dates accept `YYYY-MM-DD` or RFC3339. A date-only `--until` includes that date. The command reads at most `--limit` observations (default 500, maximum 2000), orders them with the memory importance score, includes up to eight key memories, and writes Markdown. Without `--output`, it prints the brief to stdout.

## Check memory health

```sh
recalldock doctor --check memory_health --project my-app --json
```

The check reports active observation counts, orphan relations, explicit conflict relations, and overdue reviews. Findings are informational or warnings; suggested repairs require operator review. The diagnostic does not modify memory.

## Import an assistant export

```sh
# ChatGPT conversations.json
recalldock import --format chatgpt ./conversations.json

# Claude conversation export JSON
recalldock import --format claude ./claude-export.json

# One Markdown file or a directory tree of Markdown files
recalldock import --format markdown ./assistant-notes
```

The JSON parsers accept ChatGPT `conversations.json` (an array or an object with a `conversations` array) and Claude export conversations. Markdown import reads `.md` files and uses the first heading as the title when present. Imported entries are stored as `conversation` memories in global scope; this command has no project selector and does not import into a selected project. The full conversation text is retained in the local database, so inspect the export before importing. Import identity checks reject conflicting records. JSON conversation identities use the source UUID/ID, or a title-and-content digest when no ID is present, independent of the export filename and array order. ChatGPT imports follow the selected `current_node` parent chain; malformed or ambiguous graphs are rejected before writing. Missing or invalid source creation dates (including Markdown files) use `1970-01-01T00:00:00Z` to represent an unknown date and keep unchanged replays stable. Modified content under an existing source ID still reports an identity conflict. The new JSON identity scheme does not migrate records imported by earlier versions; re-importing those JSON records may create additional copies. Previously imported Markdown records with an import-time creation date will report an identity conflict. Existing records are preserved for operator review.

The existing RecallDock interchange format remains available as `recalldock import ./recalldock-export.json`.
