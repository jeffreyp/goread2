#!/bin/bash
#
# Bounded post-promote health watch.
#
# Polls Cloud Monitoring for a fixed window after a production traffic
# migration, watching the same signals as monitoring/alert-policies.yaml
# (5xx rate, instance count, Datastore read/write rate, egress) plus p95
# latency. Exits 1 the moment any signal breaches its threshold for that
# signal's configured duration, so the caller can trigger an auto-rollback
# without waiting out the rest of the window. p95 latency is the exception: a
# sustained breach only warns. Exits 0 if the whole window
# passes clean. Also exits 0, with a warning, if no signal returned any data:
# that says nothing about the release, so it must not cause a rollback.
#
# Requires the caller to already be authenticated (gcloud auth) as a
# principal with roles/monitoring.viewer.
#
# Usage: scripts/post-promote-health-watch.sh <project-id>
#   env overrides: WATCH_SECONDS (default 900), POLL_INTERVAL_SECONDS (default 60)

set -u

PROJECT="${1:-}"
if [ -z "$PROJECT" ]; then
  echo "Usage: $0 <project-id>" >&2
  exit 2
fi

WATCH_SECONDS="${WATCH_SECONDS:-900}"
POLL_INTERVAL_SECONDS="${POLL_INTERVAL_SECONDS:-60}"

# Thresholds mirrored from monitoring/alert-policies.yaml (same filter,
# aligner, reducer, and duration as the deployed alert policy). p95 latency
# has no corresponding alert policy today; 3000ms is several times the app's
# typical value (~350ms).
declare -A FILTER=(
  [5xx]='resource.type="gae_app" AND metric.type="appengine.googleapis.com/http/server/response_count" AND metric.label.response_code>=500 AND metric.label.response_code<600'
  [latency_p95]='resource.type="gae_app" AND metric.type="appengine.googleapis.com/http/server/response_latencies"'
  [instances]='resource.type="gae_app" AND metric.type="appengine.googleapis.com/system/instance_count"'
  [ds_read]='resource.type="datastore_request" AND metric.type="datastore.googleapis.com/api/request_count" AND metric.label.api_method="Lookup"'
  [ds_write]='resource.type="datastore_request" AND metric.type="datastore.googleapis.com/api/request_count" AND (metric.label.api_method="Put" OR metric.label.api_method="Commit")'
  [egress]='resource.type="gae_app" AND metric.type="appengine.googleapis.com/system/network/sent_bytes_count"'
)
declare -A ALIGNER=(
  [5xx]=ALIGN_RATE
  [latency_p95]=ALIGN_PERCENTILE_95
  [instances]=ALIGN_MEAN
  [ds_read]=ALIGN_RATE
  [ds_write]=ALIGN_RATE
  [egress]=ALIGN_RATE
)
declare -A REDUCER=(
  [5xx]=REDUCE_SUM
  [latency_p95]=REDUCE_MEAN
  [instances]=REDUCE_SUM
  [ds_read]=REDUCE_SUM
  [ds_write]=REDUCE_SUM
  [egress]=REDUCE_SUM
)
declare -A THRESHOLD=(
  [5xx]=0.1
  [latency_p95]=3000
  [instances]=5
  [ds_read]=16.67
  [ds_write]=8.33
  [egress]=1677721.6
)
# duration each policy requires the breach to sustain, from alert-policies.yaml
declare -A DURATION_SECONDS=(
  [5xx]=180
  [latency_p95]=180
  [instances]=600
  [ds_read]=300
  [ds_write]=300
  [egress]=300
)

# Signals that warn instead of failing the watch. The latency metric has no path
# label, so one slow feed-refresh request raises it for the whole app, whatever
# the release did.
declare -A WARN_ONLY=([latency_p95]=1)

# Length of one metric point. Every threshold applies to a one-minute value.
POINT_SECONDS=60

# The watch covers whole minutes from its own start, so nothing the previous
# version did counts against the release.
WATCH_START=$(( ($(date +%s) + POINT_SECONDS - 1) / POINT_SECONDS * POINT_SECONDS ))

# Prints "<newest value> <longest breach in seconds>" for a signal, or nothing
# if it has no data yet. A breach is a run of consecutive minutes above the
# threshold; a minute without a point ends it. Every poll reads the whole watch
# again, so a minute counts once however many polls see it, and points that
# arrive late are still counted.
query_signal() {
  local key="$1"
  # Whole minutes keep the point boundaries the same from poll to poll.
  local end
  end=$(( $(date +%s) / POINT_SECONDS * POINT_SECONDS ))
  if [ "$end" -le "$WATCH_START" ]; then return; fi

  local response
  response=$(curl -s -G "https://monitoring.googleapis.com/v3/projects/${PROJECT}/timeSeries" \
    -H "Authorization: Bearer ${ACCESS_TOKEN}" \
    --data-urlencode "filter=${FILTER[$key]}" \
    --data-urlencode "interval.startTime=$(date -u -d "@${WATCH_START}" +%Y-%m-%dT%H:%M:%SZ)" \
    --data-urlencode "interval.endTime=$(date -u -d "@${end}" +%Y-%m-%dT%H:%M:%SZ)" \
    --data-urlencode "aggregation.alignmentPeriod=${POINT_SECONDS}s" \
    --data-urlencode "aggregation.perSeriesAligner=${ALIGNER[$key]}" \
    --data-urlencode "aggregation.crossSeriesReducer=${REDUCER[$key]}")

  local error
  error=$(echo "$response" | jq -r '.error.message // empty' 2>/dev/null || echo "response is not JSON")
  if [ -z "$response" ]; then error="no response"; fi
  if [ -n "$error" ]; then
    echo "[health-watch] ${key}: query failed: ${error}" >&2
    return
  fi

  echo "$response" | jq -r --argjson limit "${THRESHOLD[$key]}" --argjson step "$POINT_SECONDS" '
    [.timeSeries[0].points[]? | {
      at: (.interval.endTime | fromdateiso8601),
      value: (.value | .doubleValue // .int64Value | tonumber)
    }] | sort_by(.at) | select(length > 0)
    | last.value as $newest
    | reduce .[] as $p ({at: 0, run: 0, longest: 0};
        .run = (if $p.value <= $limit then 0
                elif $p.at - .at == $step then .run + $step
                else $step end)
        | .at = $p.at
        | .longest = ([.longest, .run] | max))
    | "\($newest) \(.longest)"'
}

data_points=0
warned=""
elapsed=0
while [ "$elapsed" -lt "$WATCH_SECONDS" ]; do
  ACCESS_TOKEN="$(gcloud auth print-access-token)"

  for key in "${!FILTER[@]}"; do
    read -r value breach <<< "$(query_signal "$key")"
    if [ -z "$value" ]; then
      echo "[health-watch] ${key}: no data point this poll (skipping)"
      continue
    fi
    data_points=$(( data_points + 1 ))

    echo "[health-watch] ${key}: ${value} (threshold ${THRESHOLD[$key]}), longest breach ${breach}s of ${DURATION_SECONDS[$key]}s"

    if [ "$breach" -ge "${DURATION_SECONDS[$key]}" ]; then
      if [ -n "${WARN_ONLY[$key]:-}" ]; then
        # Once per signal; the readings above still log every poll.
        if [[ " $warned " != *" $key "* ]]; then
          echo "::warning::${key} exceeded ${THRESHOLD[$key]} for ${DURATION_SECONDS[$key]}s (latest value: ${value}). This does not trigger a rollback. Check whether a feed refresh was running."
          warned="$warned $key"
        fi
        continue
      fi
      echo "::error::Health watch breach: ${key} exceeded threshold ${THRESHOLD[$key]} for ${DURATION_SECONDS[$key]}s (latest value: ${value})" >&2
      exit 1
    fi
  done

  sleep "$POLL_INTERVAL_SECONDS"
  elapsed=$(( elapsed + POLL_INTERVAL_SECONDS ))
done

if [ "$data_points" -eq 0 ]; then
  echo "::warning::The health watch got no metrics in ${WATCH_SECONDS}s, so it checked nothing. Look at the site and its logs."
  exit 0
fi

echo "[health-watch] ${WATCH_SECONDS}s window finished without a breach that needs a rollback"
exit 0
