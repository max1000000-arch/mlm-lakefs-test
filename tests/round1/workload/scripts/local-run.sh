#!/bin/bash
# Local loop: build, start the whole deployment, run the workload for $1 seconds (default 300), print assertion summary.
set -e
cd "$(dirname "$0")/../config"
SECS=${1:-300}
OUT=${OUT:-$(mktemp -d)}
export COMPOSE_FILE=docker-compose.yaml:docker-compose.local.yaml
docker compose down -v >/dev/null 2>&1 || true
docker compose up -d --build
docker compose exec -T driver /opt/antithesis/test/v1/main/first_start_workload
timeout 600 sh -c 'until docker compose exec -T driver grep -qs antithesis_setup /tmp/sdk.jsonl; do sleep 5; done'
sleep "$SECS"
docker compose cp driver:/tmp/sdk.jsonl "$OUT/sdk.jsonl"
docker compose logs driver > "$OUT/driver.log" 2>&1
for s in lakefs1 lakefs2; do docker compose cp $s:/tmp/sdk.jsonl "$OUT/sdk-$s.jsonl" 2>/dev/null || true; done
docker compose stop
echo "output in $OUT"
jq -rs '[.[].antithesis_assert // empty] | group_by(.message)[]
  | select(if .[0].assert_type == "sometimes" then any(.hit and .condition) | not
           else any(.hit and (.condition | not)) or (.[0].must_hit and (any(.hit) | not)) end)
  | "\(.[0].display_type)\t\(.[0].message)"' "$OUT"/sdk*.jsonl
