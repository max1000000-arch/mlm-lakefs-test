#!/bin/bash
# lakeFS v1.88.0 (release binary, local settings): SIGTERM does not drain in-flight requests.
# gracefulShutdown() (cmd/lakefs/cmd/run.go) derives its 30s timeout from the ALREADY-CANCELLED signal
# context, so server.Shutdown returns "context canceled" at once instead of waiting for the request.
# Usage: LAKEFS_BIN=/path/to/lakefs ./repro2_graceful_shutdown.sh
BIN=${LAKEFS_BIN:-$HOME/lakefs-test/bin/lakefs}; D=$(mktemp -d); P=8765
export LAKEFS_DATABASE_TYPE=local LAKEFS_DATABASE_LOCAL_PATH=$D/kv LAKEFS_BLOCKSTORE_TYPE=local \
  LAKEFS_BLOCKSTORE_LOCAL_PATH=$D/blocks LAKEFS_AUTH_ENCRYPT_SECRET_KEY=x LAKEFS_LISTEN_ADDRESS=127.0.0.1:$P \
  LAKEFS_INSTALLATION_USER_NAME=admin LAKEFS_INSTALLATION_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE \
  LAKEFS_INSTALLATION_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY LAKEFS_STATS_ENABLED=false
A=AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY
$BIN run > $D/lakefs.log 2>&1 & PID=$!
until curl -sf localhost:$P/api/v1/healthcheck >/dev/null; do sleep 0.5; done
curl -s -u $A -X POST localhost:$P/api/v1/repositories -H 'content-type: application/json' \
  -d '{"name":"demo","storage_namespace":"local://demo","default_branch":"main"}' -o /dev/null
head -c 2000000 /dev/urandom > $D/obj
# a 2 MB upload throttled to 400 KB/s (~5 s): it is still in flight when SIGTERM arrives
( curl -s -u $A -o $D/up.out -w "upload: HTTP %{http_code}  curl_exit=%{exitcode}\n" --limit-rate 400k \
    -F content=@$D/obj "localhost:$P/api/v1/repositories/demo/branches/main/objects?path=big" ) &
CURL=$!
sleep 1.5; T0=$(date +%s.%N); kill -TERM $PID
wait $PID; echo "lakefs exited after $(echo "$(date +%s.%N) - $T0" | bc) s (upload still had ~3 s to go)"
wait $CURL
echo "--- lakefs log (tail):"; grep -E "Shutting down|Failed shutting|panic|fatal" $D/lakefs.log
echo "EXPECTED: lakeFS waits for the upload (up to 30 s), upload gets HTTP 201, no 'Failed shutting down'."
