# Round 1: lakeFS v1.88.0, four 12-hour Antithesis runs

**Working notes from round 1, kept as written.** The current findings are in the [report](../../report%20of%20findings/lakefs-antithesis-findings.md);
where these notes differ from it, the report is right. Corrections since these notes were written:

- The "not confirmed" stale or missing reads were confirmed in round 2 and are bug 1 in the report.
- The shutdown crash is not specific to the instrumented build: it reproduces in a unit test with and without cgo (bug 3).
- "The loser retries or gets a retriable error" is not a documented guarantee; the docs allow a losing commit to fail. The bug is the 500 status (bug 6).
- Paths in these notes (`repro/`, `local-tests/`, `workload/`, `report of findings/`) are relative to this folder, except `report of findings/`, which is at the repository root.

## Rounds
- **Round 1:** four 12-hour Antithesis runs plus local tests. Everything below this index.
- **Round 2:** 36 h and 48 h runs, one new confirmed finding (an acknowledged write reads as missing during a commit) and fresh evidence for the
  two earlier ones: [`round2/`](../round2/README.md).
- **Round 3:** one 48-hour run on new areas (tags, revert and cherry-pick, branch recreate, GC, import) with the known findings steered out.
  Four new problems around database failures, one of them a server crash already fixed upstream: [`round3/`](../round3/README.md).

Goal: test the guarantees lakeFS makes (atomic commits, branch isolation, immutable commits, correct merges,
S3-gateway/API consistency, correct behavior under concurrency and faults) against the latest release, **v1.88.0**,
run without Kubernetes, and report only findings that are confirmed as real lakeFS bugs.

## Summary

| # | Finding | Status | Impact |
|---|---------|--------|--------|
| 1 | Concurrent commits on one branch return HTTP **500 `predicate failed`** instead of retrying or returning 409/429 | Confirmed (local and Antithesis) | Parallel committers see spurious 500s; retry logic keyed on 409/429 does not fire. No data loss seen. |
| 2 | **SIGTERM does not drain in-flight requests**; the node can crash while shutting down | Confirmed on the stock release binary (the abort); crash seen only in the instrumented Antithesis build | Restarts and deploys abort running requests (e.g. uploads). |
| - | Stale or missing reads of acknowledged writes near a commit | **Not confirmed** (seen only in Antithesis, not reproduced elsewhere) | Lead only. See below. |

### 1. Concurrent commits return 500 `predicate failed`
- **Guarantee:** concurrent commits are handled by optimistic locking (lakeFS internals docs): the loser retries or gets a
  retriable error.
- **Cause:** in `pkg/graveler/graveler.go`, `Graveler.Commit` seals the staging token with a bare `RefManager.BranchUpdate`
  and not `retryBranchUpdate`. A compare-and-set collision there leaks `kv.ErrPredicateFailed`, which the API returns as a 500.
  The same call is on upstream master.
- **Evidence:** 475 to 512 failures per 12-compute-hour Antithesis run. Local repro: 45 of 80 parallel commits.
- **Repro:** `repro/repro1_commit_500.sh` (needs lakeFS on `localhost:8000`, see "Running lakeFS" below).

### 2. SIGTERM does not drain in-flight requests
- **Cause:** `gracefulShutdown` in `cmd/lakefs/cmd/run.go` waits for the signal context to be cancelled and then derives its
  30 s timeout from that already-cancelled context, so `server.Shutdown` returns `context canceled` immediately. The deferred
  `catalog.Close()` then frees the Pebble block cache while handlers still run.
- **Evidence:** on the stock v1.88.0 binary, lakeFS exits in 0.19 s and an in-flight upload is aborted (curl exit 52); log shows
  `Failed shutting down service [0]: context canceled`. In Antithesis (cgo-enabled build) also Pebble panics and a SIGSEGV.
- **Repro:** `repro/repro2_graceful_shutdown.sh` (self-contained; starts its own lakeFS on port 8765).

### Not confirmed: stale or missing reads near a commit
1 to 14 hits per run (API and S3 gateway): an acknowledged, never-deleted key read as missing, or an older value returned.
A plausible race exists (a reader's single branch snapshot versus the asynchronous drop of the sealed staging token after a
commit), but I could not reproduce it outside Antithesis, even with injected Postgres latency
(`repro/repro3_read_miss_during_commit.py`, `repro/delay_proxy.py`). A commit nearly always runs in the workload, so overlap
alone proves nothing. Not reported as a bug.

### Discarded
- S3 ETag/body mismatches: bug in my driver (minio's reader issues several ranged requests). Fixed by using one presigned GET.
- lakeFS exit code 1: by design (fatal exit when Postgres is unreachable at startup).
- Exit code 139 and bash/dash SIGSEGV: from the startup wrapper script I added, not attributed to lakeFS; cause unexplained.

### Guarantees that held (all four Antithesis runs)
Commit atomicity; merge atomicity and exact results; conflict detection with no silent overwrite and nothing applied on conflict;
branch isolation; commit immutability and branch-from-commit equality; merge commits have two parents; acknowledged writes and
merges durable and visible from every node after faults; S3 gateway and API agree on committed listings and ETags.

## How it was tested

1. **Local first pass** (`local-tests/`): Python scripts against the v1.88.0 release binary (`lakefs run`, local KV and blockstore):
   atomic commit, isolation, immutability, the merge conflict table, gateway/API parity, concurrent commits and merges.
   This is where finding 1 first appeared.
2. **Antithesis** (`workload/`): lakeFS built from the v1.88.0 tag with Antithesis coverage instrumentation, two nodes sharing Postgres
   and a blockstore volume, `high_availability` faults, driver excluded from faults. The driver (Go, hegel) runs a concurrent state
   machine and asserts each guarantee with `assert.Always`. Four runs of 12 compute hours (48 of a 300 hour budget):
   `09646cf74218d8842c74c364c57cda16-69-2`, `d6c9c635976a67f9e0799a871e6c6de4-69-2`,
   `dca86c7a95f58e7f3f8f578d81dfb03e-69-2`, `f55f6721c5ac4fc1a40a740491c41bb5-69-2`.
3. **Triage:** each failing property was read in the run logs and, where useful, replayed at the failing moment with `snouty runs exec`.
   Only items that reproduced outside the test harness are listed as confirmed.

## Layout
- `repro/`: minimal repros (`repro1_*.sh`, `repro2_*.sh`, `repro3_*.py`), `run-local-lakefs.sh` (starts lakeFS locally), `delay_proxy.py`.
- `local-tests/`: the first-pass Python tests (`lib.py` plus `t1.py` to `t6.py`). Needs `boto3` and `requests`.
- `workload/`: the Antithesis workload (`config/` compose, `driver/` Go driver, `sut/` Dockerfile, entrypoint and the one-assertion
  patch for lakeFS, `scripts/`). See `workload/README.md`.
- `report of findings/`: the written report.

## Running lakeFS locally (no Kubernetes)
```sh
curl -sLO https://github.com/treeverse/lakeFS/releases/download/v1.88.0/lakeFS_1.88.0_Linux_x86_64.tar.gz
tar xzf lakeFS_1.88.0_Linux_x86_64.tar.gz     # gives ./lakefs
```
Then use `repro/run-local-lakefs.sh` (expects the binary at `bin/lakefs` next to a `data/` dir; adjust the path), or let
`repro2_graceful_shutdown.sh` start its own copy via `LAKEFS_BIN=/path/to/lakefs`.
The credentials in the scripts are the public example keys from the lakeFS docs, not real secrets.

## Building the Antithesis workload
The SUT Dockerfile builds from a lakeFS checkout at tag `v1.88.0`: copy `workload/` to `<lakeFS repo>/antithesis/lakefs/`, then
`antithesis/lakefs/scripts/launch.sh <max-compute-hours>`. Requires `snouty`, Docker and an Antithesis tenant.
The assertion cataloguer is skipped for lakeFS (`ANTITHESIS_SKIP_CATALOG=1`) because it cannot type-check lakeFS's generated protobuf files.

## Caveats
Only Postgres KV with a local blockstore was tested. No real S3 storage, garbage collection, import or hooks.
