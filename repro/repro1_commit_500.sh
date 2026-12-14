#!/bin/bash
# lakeFS v1.88.0: concurrent commits on ONE branch return HTTP 500 "predicate failed"
# Usage: ./repro1_commit_500.sh   (lakeFS at localhost:8000, default creds below)
L=${LAKEFS:-http://localhost:8000}; AUTH="AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
R=repro-$RANDOM
curl -s -u $AUTH -X POST $L/api/v1/repositories -H 'content-type: application/json' \
  -d "{\"name\":\"$R\",\"storage_namespace\":\"local://$R\",\"default_branch\":\"main\"}" -o /dev/null
: > /tmp/codes.$R
for round in $(seq 1 10); do
  for i in $(seq 1 8); do   # 8 writers each stage one object, then commit, all in parallel
    ( curl -s -u $AUTH -X POST "$L/api/v1/repositories/$R/branches/main/objects?path=r$round/f$i" -F content=@<(echo $round-$i) -o /dev/null
      curl -s -u $AUTH -X POST $L/api/v1/repositories/$R/branches/main/commits -H 'content-type: application/json' \
        -d '{"message":"c"}' -w '%{http_code} ' -o /tmp/body.$R.$round.$i >> /tmp/codes.$R ) &
  done; wait
done
echo "status codes:"; tr ' ' '\n' < /tmp/codes.$R | sort | uniq -c
echo "500 bodies:"; grep -h . /tmp/body.$R.* | sort | uniq -c
