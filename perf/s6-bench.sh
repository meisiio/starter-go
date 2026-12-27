#!/usr/bin/env bash
# RCN-NFR-01: three runs, each on empty case tables, each checked against stub/data/expected.json.
#   bash perf/s6-bench.sh <name> [limit_seconds] [runs]
set -euo pipefail
export MSYS_NO_PATHCONV=1
export COMPOSE_PATH_SEPARATOR=:  # same separator on Windows, Linux and macOS
export COMPOSE_FILE=${COMPOSE_FILE:-docker-compose.yml:docker-compose.perf.yml}
# Session 12: the run is started by an operator. OPERATOR_TOKEN must match an entry of
# RCN_OPERATORS with which the rcn container was started (scripts/new_operator_token.sh).
: "${OPERATOR_TOKEN:?set OPERATOR_TOKEN}"
name=${1:?usage: bash perf/s6-bench.sh <name> [limit_s] [runs]}
limit=${2:-60}
runs=${3:-3}
db=(docker compose exec -T postgres psql -v ON_ERROR_STOP=1 -U "${DB_USER:-admin}" -d "${DB_NAME:-labbank_reconciliation}")
expected=$(grep -o '"total": *[0-9]*' stub/data/expected.json | grep -o '[0-9]*$')
times=()
for ((i = 1; i <= runs; i++)); do
  "${db[@]}" -q < perf/seed.sql >/dev/null
  out=$(bash perf/run.sh k6/run-duration.js -e NAME="$name" -e RUNS=1 -e LIMIT_S="$limit" \
        -e BASE_URL=http://rcn:8086/api/v1 -e OPERATOR_TOKEN="$OPERATOR_TOKEN" -e BODY=data/run-body.json)
  echo "$out"
  got=$("${db[@]}" -At -c 'SELECT count(*) FROM exceptions' | tr -d '\r')
  [[ $got == "$expected" ]] || { echo "FAIL: $got exceptions, expected $expected"; exit 1; }
  grep -q "NFR < $limit s: MET" <<<"$out" || { echo "FAIL: run over ${limit}s or not finished"; failed=1; }
  times+=("$(grep -o 'median [0-9.]* s' <<<"$out" | awk '{print $2}')")
done
echo "$name: runs ${times[*]} s, median $(printf '%s\n' "${times[@]}" | sort -n | sed -n "$(((runs + 1) / 2))p") s, exceptions $expected/$expected"
exit "${failed:-0}"
