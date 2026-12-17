# Round 2: lakeFS v1.88.0, 36 h and 48 h Antithesis runs

**Working notes from round 2, kept as written.** The current findings are in the [report](../../report%20of%20findings/lakefs-antithesis-findings.md);
where these notes differ from it, the report is right. Round 1's notes are in [`round1/`](../round1/README.md). Corrections since these notes were written:

- The cause of bug 1 below is no longer "likely": a deterministic unit test proves it ([`Unit test reproductions/readmiss/`](../../Unit%20test%20reproductions/readmiss/)).
- "Nothing is lost" holds for reads and listings only. The same race lets an `If-None-Match: *` create overwrite an existing object.
- The shutdown crash also reproduces without cgo.

## At a glance

| # | Bug | Status | Impact | Evidence |
|---|-----|--------|--------|----------|
| 1 | **A write that lakeFS acknowledged reads as missing while a commit runs on the same branch** | **New, confirmed** on the stock release binary | Breaks read-your-writes. Transient, no data loss | Antithesis (465 and 716 failures) and a local repro |
| 2 | Concurrent commits fail with HTTP 500 `predicate failed` | Round 1 finding, seen again | Clients get 500s instead of a retriable 409/429 | Antithesis, both runs |
| 3 | SIGTERM does not drain in-flight requests | Round 1 finding, seen again | Deploys and restarts abort running requests and can crash the node | Antithesis, both runs |

Setup: lakeFS **v1.88.0** (still the latest release when these ran), two nodes sharing Postgres, `high_availability` faults, driver excluded from faults.

| Run | Compute hours | Run ID |
|-----|---------------|--------|
| 1 | 36 | `673c70b31925e13103176089aeef76a8-69-2` |
| 2 | 48 | `fb33909a9166331353ddb89d349aca3a-69-2` |

---

## Bug 1: acknowledged write reads as missing during a commit (NEW)

**What happens.** A client writes an object and gets success. While any commit on that branch is running, a read of that object on the API or
the S3 gateway returns 404 or "no such key", and a listing leaves it out. A moment later the object is there again. Nothing is lost.

**Why it matters.** lakeFS tells the client the write succeeded, so "write, then read it back" must work. Pipelines that write a file and
immediately read or list it while another job commits the same branch can fail or silently skip data. The window is short (usually the first
50 ms of a commit), so it shows up as rare flaky failures that are hard to diagnose.

**How it was found.**
1. Round 1 saw 1 to 14 such misses per run and could not reproduce them outside Antithesis, so it was left as an unconfirmed lead.
2. For round 2 a new driver rule, `RuleCommitRace`, hits that window on purpose: it writes a fresh unique key, waits for the acknowledgement, then
   commits the branch on a random node while four goroutines read the key (and three older keys) on both nodes through the API and the S3
   gateway, until 300 ms after the commit returns. Any miss fails an `assert.Always`. Run 2 added a listing reader.
3. Run 1: the assertion failed **465** times (680 passes). Run 2: **716** failures. Almost all are the freshly written key, within about 50 ms of
   the commit start, on both nodes and both paths.
4. A minimal repro with plain HTTP calls then reproduced it on the **stock v1.88.0 release binary**, outside Antithesis.

**How we know it is a lakeFS bug and not the test.** Each key is unique, written once, acknowledged (2xx or S3 success) before the commit
starts, and never deleted or overwritten. No other rule touches those keys. The repro needs none of the Antithesis harness, and all keys are
readable afterwards.

**Repro.** [`repro/repro4_ack_then_commit.py`](repro/repro4_ack_then_commit.py), stock binary, two nodes on one Postgres:

| Setup | Misses |
|-------|--------|
| two nodes, point read | 3 of 1000 iterations |
| one node, point read | 1 of 1000 |
| two nodes, listing API (`MODE=list`) | 2 of 1000 |

**Likely cause** (from reading the source, not proven by a patch). `Graveler.Get` takes one snapshot of the branch (commit, staging token,
sealed tokens), then reads staging, each sealed token and finally the old commit. `Commit` swaps the branch to the new commit and only then calls
`DropAsync` on the sealed tokens. A reader on the old snapshot can find its sealed token already dropped while the key is not in the old commit.

**Limits of the evidence.** Run 2's failure details do not record whether a listing or a point read failed, so the Antithesis count alone does
not separate them. The local repro covers point reads and the listing API. The S3 listing path was exercised in Antithesis but not reproduced locally.
Full write-up: [`FINDING-3-read-miss-during-commit.md`](FINDING-3-read-miss-during-commit.md).

---

## Bug 2: commit returns HTTP 500 `predicate failed` (round 1, seen again)

**What happens.** Commits racing on one branch can fail with a raw internal key-value error as HTTP 500. **Why it matters:** retry logic keyed on
409/429 does not fire, so parallel committers see spurious errors. No data loss seen.
**New evidence:** the property "no API response exposes the raw KV 'predicate failed' error" failed **488** times in run 1 and **699** in run 2.
The new rule adds commit pressure, so the rate is higher than round 1; the diagnosis is unchanged. Repro and cause: round 1,
`../repro/repro1_commit_500.sh`.

## Bug 3: SIGTERM does not drain in-flight requests (round 1, seen again)

**What happens.** On shutdown lakeFS cancels in-flight requests immediately and can crash while doing so. **Why it matters:** every restart or
deploy aborts running requests, such as uploads. **New evidence:** in both runs the Pebble panics (`pebble: inconsistent reference count`) and node
crashes follow the log line `Failed shutting down service [0]: context canceled`, as in round 1. Repro and cause: round 1,
`repro/repro2_graceful_shutdown.sh`. No new cause.

---

## Seen, not claimed
- "Every lakeFS node serves requests again once faults stop" failed 31 times in run 1 and 78 in run 2 (round 1 reported it as holding). It probably
  follows from the crashes in bug 3, but that is **not verified**, so it is not reported as a finding.
- Exit codes 1 and 139 and the `dash` crashes are the startup-wrapper items already discarded in round 1.

## What changed in the driver
Applied on a copy of the round 1 workload; the original `workload/` is untouched.
- [`driver-changes/run1-commit-race-rule.patch`](driver-changes/run1-commit-race-rule.patch), against `workload/driver/main.go`: adds `RuleCommitRace`.
- [`driver-changes/run2-listing-reader.patch`](driver-changes/run2-listing-reader.patch), applied after it: one reader lists the key by its exact path
  (API or S3) and requires it, with the checksum of its value.
- Not included as files: a distinct compose project name, driver image tag and test name per run. The SUT image and fault profile are unchanged.

To rebuild a run, apply the patches in order to `workload/driver/main.go`, then follow "Building the Antithesis workload" in the top-level README.

## Reproduce locally
Run two stock v1.88.0 nodes on one Postgres (download in the top-level README), call `POST /api/v1/setup_lakefs` once with the example
credentials the scripts use (the public keys from the lakeFS docs, not real secrets), then:
```sh
LAKEFS=http://localhost:8771,http://localhost:8772 ITERS=1000 python3 repro/repro4_ack_then_commit.py
MODE=list LAKEFS=http://localhost:8771,http://localhost:8772 ITERS=1000 python3 repro/repro4_ack_then_commit.py
```

## Caveats
Same as round 1 (Postgres KV, local blockstore, no real S3, GC, import or hooks). The misses are rare per iteration (about 0.1 to 0.3 percent
locally), so a short run can come back clean.
