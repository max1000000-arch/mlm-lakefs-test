# Antithesis workloads

## lakefs/ — lakeFS v1.88.0 guarantees

Tests lakeFS (built from the `v1.88.0` tag, coverage-instrumented) as two nodes sharing one Postgres (KV) and one
local blockstore volume, under the `high_availability` fault profile (the driver is excluded from faults).

**Driver** (`lakefs/driver`, Go + hegel): a concurrent state machine over one repository per test case.
Rules: put/delete through the API and the S3 gateway, reads against a per-key write history, commit,
re-read old commits, branch-from-commit, and a "private flow" that builds a branch with an exact model, commits it
while a poller watches the committed view, then merges it into an integration branch (`m0`) that only receives merges.
Quiescent check (faults paused): all nodes serve again and every acknowledged write is visible from every node.

**Properties** (each an `assert.Always` in the driver, plus one in lakeFS itself via `lakefs/sut/antithesis.patch`):
commit atomicity, merge atomicity, no lost acknowledged writes, read-your-writes (overlap-aware), branch isolation,
commit immutability, branch-from-commit equality, exact merge results and conflict detection (no silent overwrite,
nothing applied on conflict), merge commits have two parents, API/S3-gateway agreement (ETag = MD5, listings),
durability after faults, and "no raw KV `predicate failed` error is ever returned to a client".

**Build / run**
- `lakefs/scripts/local-run.sh [seconds]` — local loop (assertions summary from `ANTITHESIS_SDK_LOCAL_OUTPUT`).
- `lakefs/scripts/launch.sh <max-compute-hours>` — build, `snouty validate`, `snouty launch`.
- SUT image: lakeFS source + `sut/antithesis.patch`, built with `antithesis-go-toolexec` with
  `ANTITHESIS_SKIP_CATALOG=1` (assertion cataloguing fails to type-check lakeFS's generated protobuf files).
  The lakeFS-side assertion is therefore reported when hit, but is not cataloged as "must be reached".

**Known findings** (v1.88.0): commits racing on one branch can return HTTP 500 `predicate failed`;
`SIGTERM` does not drain in-flight requests (and can crash the node). Repros: `~/lakefs-test/repro/`.
