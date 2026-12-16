#!/usr/bin/env bash
# lakeFS v1.88.0: every GC "prepare commits" run leaves the local gc.db store behind in the node's working directory.
# Usage: LAKEFS=http://127.0.0.1:8795 ./repro7_gc_store_never_cleaned.sh   (run it from the node's working directory)
set -eu
A="Authorization: Basic $(printf 'AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY' | base64 -w0)"; H='Content-Type: application/json'; B="${LAKEFS:-http://127.0.0.1:8795}/api/v1"
r="gcrepo-$RANDOM"
curl -s -o /dev/null -X POST "$B/repositories" -H "$A" -H "$H" -d "{\"name\":\"$r\",\"storage_namespace\":\"local://$r\",\"default_branch\":\"main\"}"
curl -s -o /dev/null -X PUT "$B/repositories/$r/settings/gc_rules" -H "$A" -H "$H" -d '{"default_retention_days":7,"branches":[]}'
echo "before: $(ls -d gc.db 2>&1)"
for n in 1 2 3; do
  id=$(curl -s -X POST "$B/repositories/$r/gc/prepare_commits/async" -H "$A" | python3 -c 'import sys,json; print(json.load(sys.stdin)["id"])')
  for i in $(seq 1 30); do curl -s "$B/repositories/$r/gc/prepare_commits/status?id=$id" -H "$A" | grep -q '"completed":true' && break; sleep 1; done
  echo "after run $n (completed): $(ls -d gc.db 2>&1) -> $(ls gc.db | tr '\n' ' ')"
done
