#!/bin/sh
# Run lakeFS as a child that receives signals. Restart it ONLY if it dies within 20s of starting (it exits fatally
# when Postgres is unreachable at startup, and nothing restarts a process that exits by itself). Any later exit
# code is passed through unchanged.
export PGPASSWORD=lakefs
child=0
# Round 3: a stop signal becomes a hard kill. lakeFS never sees SIGTERM, so its graceful-shutdown path (known finding 1 of the
# shutdown bug: it does not drain requests and can crash while shutting down) is not exercised and cannot drown out other signals.
trap 'kill -KILL $child 2>/dev/null' TERM INT
while true; do
  until psql -h postgres -U lakefs -d lakefs -Atc 'select 1' >/dev/null 2>&1; do echo "waiting for postgres"; sleep 1; done
  if [ -n "$WAIT_FOR_NODE" ]; then
    until curl -sf "$WAIT_FOR_NODE/api/v1/healthcheck" >/dev/null; do echo "waiting for $WAIT_FOR_NODE"; sleep 1; done
  fi
  start=$(date +%s)
  /app/lakefs run &
  child=$!
  wait $child; rc=$?
  while [ $rc -gt 128 ] && kill -0 $child 2>/dev/null; do wait $child; rc=$?; done  # interrupted by a trapped signal
  if [ $(( $(date +%s) - start )) -lt 20 ] && [ $rc -eq 1 ]; then echo "lakefs failed during startup (rc=$rc), retrying"; sleep 1; continue; fi
  exit $rc
done
