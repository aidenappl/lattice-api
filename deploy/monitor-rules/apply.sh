#!/usr/bin/env bash
# Create the APL-925 server alert rules in Monitor from server-alerts.json.
#
#   MONITOR_API_URL=https://appleby-monitor-api.appleby.cloud \
#   MONITOR_API_KEY=<admin key for zone appleby> \
#     deploy/monitor-rules/apply.sh            # dry run: prints what it would do
#     deploy/monitor-rules/apply.sh --apply    # creates the missing rules
#
# A rule is matched by name. Existing rules are never changed or deleted, so
# re-running only adds what is missing; edit a live rule in monitor-web. Every
# rule except server.offline is created disabled (see the JSON's _comment).
# Needs curl and jq.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
file="$here/server-alerts.json"
apply=false
[[ "${1:-}" == "--apply" ]] && apply=true

: "${MONITOR_API_URL:?set MONITOR_API_URL, e.g. https://appleby-monitor-api.appleby.cloud}"
: "${MONITOR_API_KEY:?set MONITOR_API_KEY to an admin key for zone appleby}"
api="${MONITOR_API_URL%/}/v1/alert-rules"

existing="$(curl -fsS -H "X-Api-Key: $MONITOR_API_KEY" "$api" | jq -r '(.data.rules // .data // [])[] | .name')"

created=0 skipped=0
while IFS= read -r rule; do
  name="$(jq -r '.name' <<<"$rule")"
  if grep -Fxq -- "$name" <<<"$existing"; then
    echo "exists   $name"
    skipped=$((skipped + 1))
    continue
  fi
  # Monitor takes query_filters and notification_channel_ids as JSON strings.
  body="$(jq -c 'del(.event) | .query_filters |= tojson | .notification_channel_ids |= tojson' <<<"$rule")"
  if $apply; then
    curl -fsS -X POST -H "X-Api-Key: $MONITOR_API_KEY" -H 'Content-Type: application/json' -d "$body" "$api" >/dev/null
    echo "created  $name"
  else
    echo "would create  $name (enabled=$(jq -r '.enabled' <<<"$rule"))"
  fi
  created=$((created + 1))
done < <(jq -c '.rules[]' "$file")

if $apply; then
  echo "$created created, $skipped already present"
else
  echo "dry run: $created to create, $skipped already present (re-run with --apply)"
fi
