#!/usr/bin/env bash
# Run a k6 script N times inside your Compose network and print the median.
#
#   bash perf/run.sh <script> [N] -e KEY=VALUE ...
#   bash perf/run.sh k6/get.js 3 -e NAME=baseline -e BASE_URL=http://ledger:8082/api/v1 -e RATE=20 -e P95_MS=200 ...
#
# Run it from the root of your repo (where compose.yaml is). The k6 service comes from
# monitoring/compose-monitoring.yaml. Results go to perf/results/<NAME>-<time>.json.
set -euo pipefail
export MSYS_NO_PATHCONV=1          # Git Bash on Windows: do not rewrite /api/... arguments

script=${1:?usage: bash perf/run.sh <script> [N] -e KEY=VALUE ...}
shift
runs=1
if [[ ${1:-} =~ ^[0-9]+$ ]]; then runs=$1; shift; fi

mkdir -p perf/results
lines=()
for ((i = 1; i <= runs; i++)); do
  echo "=== run $i of $runs: $script"
  out=$(docker compose run --rm k6 run --quiet "$@" "$script" 2>&1) || true
  echo "$out" | grep -v '^  RESULT' | grep -vE '^time=.*level=(info|warning)' || true
  line=$(echo "$out" | grep '^  RESULT' | sed 's/^  RESULT //') || true
  [[ -n $line ]] && lines+=("$line")
  if ((i < runs)); then sleep 10; fi
done

if ((${#lines[@]} > 1)); then
  echo "=== median of ${#lines[@]} runs"
  for key in p50_ms p95_ms p99_ms throughput_rps med_s; do
    vals=$(printf '%s\n' "${lines[@]}" | grep -o "\"$key\":[0-9.]*" | cut -d: -f2 | sort -n) || true
    [[ -z $vals ]] && continue
    n=$(echo "$vals" | wc -l)
    echo "  $key: $(echo "$vals" | sed -n "$(((n + 1) / 2))p")   (all: $(echo $vals))"
  done
fi
