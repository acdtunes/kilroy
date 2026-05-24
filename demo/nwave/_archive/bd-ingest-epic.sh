#!/bin/sh
# Glue node: read the DISCOVER wave outputs, create a beads epic.
# Invoked as a tool_command kilroy node. Inherits KILROY_RUN_ID + cwd=workspace.
# Source path follows nWave convention: docs/feature/{feature-id}/discover/
set -e

FEATURE_ID="${KILROY_RUN_ID}"
DISCOVER_DIR="${KILROY_WORKSPACE:-.}/docs/feature/${FEATURE_ID}/discover"
DECISIONS="$DISCOVER_DIR/wave-decisions.md"

[ -d "$DISCOVER_DIR" ] || { echo "discover dir not found: $DISCOVER_DIR" >&2; exit 1; }
[ -f "$DECISIONS"    ] || { echo "wave-decisions.md not found: $DECISIONS" >&2; exit 1; }

# Title precedence: explicit feature-title.md > first H1 in wave-decisions.md > brief filename.
TITLE=""
if [ -f "$DISCOVER_DIR/feature-title.md" ]; then
    TITLE="$(head -n 1 "$DISCOVER_DIR/feature-title.md" | sed 's/^# *//')"
fi
[ -n "$TITLE" ] || TITLE="$(grep -m1 -E '^# ' "$DECISIONS" | sed 's/^# *//' || true)"
[ -n "$TITLE" ] || TITLE="nWave PoC feature ${FEATURE_ID}"

# Description body: the wave-decisions summary (or a pointer to the discover dir).
BODY="DISCOVER wave outputs at docs/feature/${FEATURE_ID}/discover/.

$(head -n 80 "$DECISIONS")"

EPIC_ID="$(bd create "$TITLE" -t epic -p 1 -d "$BODY" --json | jq -r '.id')"
[ -n "$EPIC_ID" ] && [ "$EPIC_ID" != "null" ] || { echo "bd create returned no id" >&2; exit 1; }

# Persist epic id alongside nWave artifacts so downstream nodes can find it.
echo "$EPIC_ID" > "$DISCOVER_DIR/epic.id"
echo "created epic $EPIC_ID for: $TITLE"
