# Feature Brief — nWave PoC seed input

A throwaway brief the Discover wave can chew on when no run-scoped
`feature_brief.md` is present. Replace this with whatever you want the
pipeline to actually build.

## Idea

A CLI utility called `bd-stats` that reads the local beads database and prints:

- count of open issues by priority
- average time-to-close for the last 30 days of closed issues
- the longest unblocked chain of dependencies in the graph

## Constraints

- Single binary, written in Go.
- Reads `.beads/issues.jsonl` (the beads export) — does not require a Dolt
  server connection.
- Output mode flags: `--json` and `--text` (default text).

## Non-goals

- No GUI, no web server, no remote sync.
- No write operations — read-only over the beads export.
