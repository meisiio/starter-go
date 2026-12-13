#!/usr/bin/env bash
# Send N requests at the same moment, split between two (or more) instances of your service.
# Works in Git Bash on Windows, and on Linux/macOS. Needs only curl.
#
#   bash scripts/fire.sh -n 10 -u /api/v1/reconciliation-runs -d body.json            # 10 POSTs across 8086,9086, unique Idempotency-Keys
#   bash scripts/fire.sh -n 10 -u /api/v1/reconciliation-runs -d body.json -k same    # 10 POSTs, ONE shared key
#   bash scripts/fire.sh -n 10 -X PATCH -u /api/v1/exceptions/<id>/resolve -d body.json -k none
#
# Options:
#   -u PATH    request path (required)
#   -d FILE    JSON body file; "{i}" in it is replaced by the request number, "{run}" by a run id
#   -n N       number of requests (default 20)
#   -X METHOD  HTTP method (default POST)
#   -p PORTS   comma-separated host ports, used in turn (default 8086,9086)
#   -b HOST    base URL without port (default http://localhost)
#   -k MODE    Idempotency-Key: "unique" (default), "same", or "none"
#   -H HEADER  extra header, can be repeated
#
# Output: count of each status code, per port and in total. Every response body is kept in
# fire-results/<run>/ so you can see what each request got. Then check the invariant in the database.
set -euo pipefail

n=20; method=POST; ports=8086,9086; base=http://localhost; keymode=unique; path=""; body=""
headers=()
while getopts "u:d:n:X:p:b:k:H:" opt; do
  case $opt in
    u) path=$OPTARG ;;
    d) body=$OPTARG ;;
    n) n=$OPTARG ;;
    X) method=$OPTARG ;;
    p) ports=$OPTARG ;;
    b) base=$OPTARG ;;
    k) keymode=$OPTARG ;;
    H) headers+=(-H "$OPTARG") ;;
    *) sed -n '2,25p' "$0"; exit 2 ;;
  esac
done
[ -n "$path" ] || { echo "missing -u PATH"; sed -n '2,25p' "$0"; exit 2; }
[ -z "$body" ] || [ -f "$body" ] || { echo "body file not found: $body"; exit 2; }
case $keymode in unique|same|none) ;; *) echo "-k must be unique, same or none"; exit 2 ;; esac

IFS=, read -r -a port_list <<< "$ports"
run=$(date +%Y%m%d-%H%M%S)
out="fire-results/$run"
mkdir -p "$out"
go="$out/.go"
shared_key="fire-$run-shared"

one() {
  local i=$1 port=${port_list[$(( $1 % ${#port_list[@]} ))]}
  local args=(-s -o "$out/$i.json" -w "%{http_code}" -X "$method" "$base:$port$path"
              -H "Content-Type: application/json" -H "X-Correlation-ID: fire-$run-$i")
  case $keymode in
    unique) args+=(-H "Idempotency-Key: fire-$run-$i") ;;
    same)   args+=(-H "Idempotency-Key: $shared_key") ;;
  esac
  if [ -n "$body" ]; then
    sed -e "s/{i}/$i/g" -e "s/{run}/$run/g" "$body" > "$out/$i.body"
    args+=(--data-binary "@$out/$i.body")
  fi
  while [ ! -e "$go" ]; do sleep 0.01; done          # wait for the start signal
  local code
  code=$(curl "${args[@]}" ${headers[@]+"${headers[@]}"} || echo 000)
  echo "$port $code" > "$out/$i.status"
}

for ((i = 1; i <= n; i++)); do one "$i" & done
sleep 1                                               # let every request reach the start line
touch "$go"                                           # ...and release them all at once
wait

echo "$method $path  x$n  ports=$ports  key=$keymode   (responses in $out/)"
echo "per port:"
cat "$out"/*.status | sort | uniq -c | sed 's/^/  /'
echo "total:"
cut -d' ' -f2 "$out"/*.status | sort | uniq -c | sed 's/^/  /'
echo "000 means the request did not reach the service (wrong port, service down)."
