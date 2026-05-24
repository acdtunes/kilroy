#!/bin/sh
# Glue node: read stories.json from the DESIGN wave, create one bd issue per
# story as a child of the epic. Source path follows nWave convention:
# docs/feature/{feature-id}/design/
set -e

FEATURE_ID="${KILROY_RUN_ID}"
WS="${KILROY_WORKSPACE:-.}"
DISCOVER_DIR="$WS/docs/feature/$FEATURE_ID/discover"
DESIGN_DIR="$WS/docs/feature/$FEATURE_ID/design"
STORIES="$DESIGN_DIR/stories.json"
EPIC_FILE="$DISCOVER_DIR/epic.id"

[ -f "$STORIES"   ] || { echo "stories.json not found: $STORIES (DESIGN wave must emit it)" >&2; exit 1; }
[ -f "$EPIC_FILE" ] || { echo "epic.id not found: $EPIC_FILE (DISCOVER ingest must run first)" >&2; exit 1; }

EPIC_ID="$(cat "$EPIC_FILE")"
COUNT="$(jq 'length' "$STORIES")"
[ "$COUNT" -gt 0 ] || { echo "stories.json has no stories" >&2; exit 1; }

i=0
while [ "$i" -lt "$COUNT" ]; do
    TITLE="$(jq -r ".[$i].title" "$STORIES")"
    DESC="$(jq -r ".[$i].description" "$STORIES")"
    PRIO="$(jq -r ".[$i].priority // 2" "$STORIES")"
    ACCEPTANCE="$(jq -r ".[$i].acceptance | map(\"- \" + .) | join(\"\n\")" "$STORIES")"

    BODY="$DESC

Acceptance:
$ACCEPTANCE

Source: docs/feature/$FEATURE_ID/design/ (DESIGN wave)"

    STORY_ID="$(bd create "$TITLE" -t task -p "$PRIO" -d "$BODY" --json | jq -r '.id')"
    bd dep add "$STORY_ID" "$EPIC_ID" --type parent-child >/dev/null
    echo "created story $STORY_ID under epic $EPIC_ID: $TITLE"
    i=$((i + 1))
done

echo "ingested $COUNT stories under $EPIC_ID"
