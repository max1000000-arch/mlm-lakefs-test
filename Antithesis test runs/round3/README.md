# Round 3: lakeFS v1.88.0, one 48-hour Antithesis run on new areas

**Working notes from round 3, kept as written.** The current findings are in the [report](../../report%20of%20findings/lakefs-antithesis-findings.md);
where these notes differ from it, the report is right. Earlier notes: [round 1](../round1/README.md), [round 2](../round2/README.md).
The bugs numbered 1 to 4 here are bugs 2, 4, 5 and 7 in the report. Corrections since these notes were written:

- The "GC rules read back exactly" failures are not caused by a settings cache; GC rules are a blockstore object and are not cached. A debugging session showed a timed-out rules update being applied when a paused node resumed. It is still a test artifact.
- Bug 3 here: that the write was applied is now shown, by a unit test and by replaying one case in a debugging session. A retried cherry-pick adds one duplicate empty commit; it does not apply data twice.
- Bug 2 here: 245 failing evaluations across ten properties were this 401. The JWT path is affected too.
- Bug 4 here: the concrete impact is the lock held for the life of the process, not growing disk use.
- Every bug now has a unit test in [`Unit test reproductions/`](../../Unit%20test%20reproductions/).

**Goal:** find NEW bugs, not re-find the three known ones. The known findings were steered out of the main flow and kept only as informational properties.

## Result at a glance

One 48-hour run, `be03041a19cf75fc0ac5c1df113976ed-69-2`, found **four problems in lakeFS**, ranked by impact:

| # | Bug | Impact | Proven on the stock v1.88.0 binary? | Independent review | Upstream |
|---|-----|--------|-------------------------------------|--------------------|----------|
| 1 | **A database error while preparing GC commits crashes the whole server** (nil-pointer panic) | **High:** any authorised GC-prepare request that meets a transient DB error kills the node | Yes, by a deterministic in-process test. Not reproduced against a live database | Real | **Already reported and fixed:** issue #10566, PR #10590, released in v1.89.0. Not a new report |
| 2 | **Valid credentials get HTTP 401 while the database is failing** | Medium: an outage looks like an authentication failure and clients that retry only on 5xx never retry | Yes (hundreds of times in 90 s) | Real | Same symptom as #9539 / PR #9540, which fixed only the remote authenticator. The default path is **not fixed in v1.89.0** |
| 3 | **HTTP 404 "commit not found" for a commit or cherry-pick that was in fact applied** | Medium: reports failure for a successful write, so a retrying client can duplicate a cherry-pick | Yes, but rare (1 cherry-pick and 1 commit in 90 s of repeated database kills) | Real | No existing report found. **Not fixed in v1.89.0** |
| 4 | **The GC local store `gc.db` is never closed or deleted** | Low: a leaked on-disk store and open handle that grows with GC runs | Yes (left behind after every run) | Real | No existing report found. **Not fixed in v1.89.0** |

**A newer release exists.** lakeFS **v1.89.0** was published on 2026-12-15. This run, like the earlier rounds, used **v1.88.0** so results stay comparable; nothing was switched. Bug 1 is fixed in v1.89.0. Bugs 2, 3 and 4 are still present there (the relevant code is unchanged).

| Run | Cap (compute hours) | Billed compute hours | Wall time |
|-----|---------------------|----------------------|-----------|
| `be03041a19cf75fc0ac5c1df113976ed-69-2` | 48 | 48.4 | 1 h 06 min |

All four bugs share one trigger: **a failing database**. The run's fault injection kills and restarts Postgres, which is the one thing every lakeFS deployment depends on, so these are the error-handling paths that matter in a real outage.

---

## What was tested

New rules and properties, all in [`workload/driver/rules3.go`](workload/driver/rules3.go):

- **Tags:** create, delete, recreate. A tag resolves to the same commit from every node, a rejected create never moves it, a deleted tag returns 404.
- **Revert and cherry-pick:** results compared to an exact model of the expected contents, including later unrelated changes and a conflict case.
- **Branch delete and recreate under the same name:** no data from the old branch on the API or the S3 gateway.
- **GC rules and retention:** rules read back as set; the prepared commit list keeps every branch head and every commit within retention.
- **Import** from a local directory: appears atomically, with exactly the source files and bytes.

Kept from rounds 1 and 2: atomic commits, exact merges, conflict detection, branch isolation, commit immutability, two-parent merge commits, durability after faults, S3 gateway against API agreement.

**Steering around the known findings** (none deleted, none can fail the run):
- Commits are serialised per branch in the driver, and the 500 `predicate failed` property is informational (`AlwaysOrUnreachable`).
- Nodes are restarted with a hard kill instead of SIGTERM, and the lakeFS-side commit assertion is informational.
- The commit-race rule runs on a separate probe repository and is informational only.

**Skipped, as allowed:**
- **MinIO as the blockstore:** its container image is not available offline (only `postgres` and `python:3-slim` are local).
- **Real GC deletion:** it needs a Spark job, which cannot run offline. The retention decision is tested, not the deletion.

Before launching, the workload ran locally twice for 10 minutes. The first run exposed three assertions of mine with non-literal messages that would have shown as failing properties in Antithesis; they were fixed. The second run was clean with 78 properties hit.

---

## Bug 1: a database error during GC prepare crashes the server

**What happens.** `POST /repositories/{repo}/gc/prepare_commits` (and the async variant) builds the list of commits to keep. If loading one commit fails, for example because the database is unreachable at that moment, the code returns a **nil iterator and no error**. The goroutine that writes the result then calls the nil iterator, panics, and takes the **whole lakeFS process** down (exit code 2).

**Why it matters.** One transient database error plus one GC request stops a node. Every in-flight request on it is lost. The trigger needs GC permission, not an admin.

**How it was found.** In the run, `lakefs1` exited with code 2 three times. The log of one example shows `panic: runtime error: invalid memory address or nil pointer dereference` in `SaveGarbageCollectionCommits.func1`, right after "Loaded single commit, probably new" warnings and while Postgres connections were failing.

**Cause (proven by code and test).** In `pkg/graveler/retention/active_commits.go` the failure is stored in `traceErr`, but the function ends with `if traceErr != nil { return nil, err }`. The `err` there is a different, still-nil variable, so the caller sees success.

**Proof.** [`repro/repro8_gc_prepare_nil_iterator_test.go`](repro/repro8_gc_prepare_nil_iterator_test.go) is a deterministic in-process test against the stock v1.88.0 packages. It panics with the same stack as the run.

**Not proven.** Two attempts to trigger it against a live node by killing Postgres under load ([`repro/repro6_gc_prepare_db_error_crash.py`](repro/repro6_gc_prepare_db_error_crash.py)) never reached the code path: the window between listing the commits and the failing lookup is narrow. That script is kept as an attempt, not as a repro.

**Upstream.** Issue #10566, "gc/prepare_commits crashes the server when a parent commit is missing", and PR #10590, merged 2026-11-08 and released in v1.89.0, which returns `traceErr`. This run's database trigger reaches the same line.

## Bug 2: valid credentials get HTTP 401 while the database is failing

**What happens.** While Postgres is down or resetting connections, requests with correct credentials come back as `401 {"message":"error authenticating request"}`. The node log shows the real cause, for example `get user admin: users/superAdmin: postgres get: failed to connect`.

**Why it matters.** 401 means "your credentials are wrong" and is not retried. A client that retries only on 5xx gives up on what is a temporary outage, and operators chasing the outage look at credentials. In the run this was the dominant failure: **9 of the 13 failing properties (tags, branch delete, GC rules delete, revert) failed only because of 401s.**

**Cause (proven).** In `pkg/api/auth_middleware.go`, `writeAuthError` returns 500 only for `auth.ErrInternalServerError`, with a comment saying this is so clients can retry. Nothing in the default embedded authenticator ever produces that error (`pkg/auth/user_auth.go`), so every database error falls through to 401.

**Reproduction.** [`repro/repro5_db_outage_status_codes.py`](repro/repro5_db_outage_status_codes.py) starts from a healthy node, kills and restarts Postgres for 60 to 150 seconds, and counts responses that are neither 2xx nor 5xx. On the stock binary it reported hundreds to thousands of such 401s per run (481 in the first 60 s run, 2,454 in a 120 s run). Every step runs only after the previous one succeeded.

**Upstream.** Issue #9539 reported the same symptom for the remote authenticator and was fixed in PR #9540 (v1.69). The default, embedded path was not covered, and v1.89.0 still has the unchanged code.

## Bug 3: 404 "commit not found" for a commit or cherry-pick that succeeded

**What happens.** A commit, or a cherry-pick of a commit that was just created, occasionally returns `404 commit not found` even though the write was applied; the commit is readable a moment later.

**Why it matters.** The client is told a successful write failed. A caller that retries a cherry-pick on that answer can apply it twice, and no-retry callers will report a phantom failure.

**Cause (proven by code).** After the write succeeds, `pkg/catalog/catalog.go` reads the commit back to build the response and replaces **any** error from that read with `ErrCommitNotFound` (`Catalog.Commit` near line 1397, `Catalog.CherryPick` near line 1882). A database error in that read therefore becomes a 404, and the original error is lost because 404s are logged only at debug level.

**Reproduction.** The same [`repro5`](repro/repro5_db_outage_status_codes.py) script, which cherry-picks an id returned by a 201. It hit the 404 in several runs (1 to 5 per 150 s), and a later GET of the same commit always returned 200.

**Not proven.** The exact database error behind each observed 404 was not captured at run time; a connect or reset error in the read-back is the likely one.

**Upstream.** No existing report found with the searches run. Unchanged in v1.89.0.

## Bug 4: the GC local store is never cleaned up

**What happens.** Each GC prepare run opens a local store at `./gc.db` (in the node's working directory) and never closes or deletes it. The store is reused by later runs.

**Why it matters.** Disk use and an open handle accumulate with repeated GC runs, and concurrent runs in one process share the same store.

**Cause (proven by code).** `NewCommitsMap` builds the struct without setting `Cleanup`, so `Close()` does nothing.

**Reproduction.** [`repro/repro7_gc_store_never_cleaned.sh`](repro/repro7_gc_store_never_cleaned.sh): on the stock binary `gc.db` was present after each of three runs.

**Upstream.** No existing report found. Not fixed in v1.89.0.

---

## Observed, not counted as lakeFS bugs

- **GC rules "read back exactly" failed 9 times:** a test-side defect. lakeFS caches settings per node for about 3 seconds (`pkg/graveler/settings/manager.go`: "eventually consistent"), so a read on another node can return the old value. The assertion should wait for the cache window.
- **Exit code 1 (99 times):** a node starting while Postgres was killed ("Failed to open KV store ... terminating connection due to administrator command"). Expected behaviour.
- **"Every node serves requests again once faults stop" failed 97 times:** it coincides with the database-outage window; the same property failed in rounds 1 and 2. Not analysed further.
- **Postgres "too many clients already":** appeared late in the run under heavy load and after hard-killed nodes. This is a limit of the test setup (default Postgres connection limit), not shown to be a lakeFS defect.
- **The three known findings** (500 `predicate failed`, SIGTERM drain, read-miss during commit) were kept informational and did not fail the run.

## Test-side defects found in my own driver (for the next round)

Most failing properties were 401s or 404s caused by bugs 2 and 3, reported once per rule. A future run should treat a 401 or an unexpected 404 as "indeterminate" in the generic rules and keep one dedicated property per bug, and the GC-rules read-back should poll across the 3-second cache window. The workload in this folder is the version that ran, unmodified.

## What is proven and what is only a likely cause

| | Proven | Only a likely cause |
|---|--------|---------------------|
| Bug 1 | The panic in the run, the faulty line, a deterministic in-process panic, the upstream fix | That a live database error reaches the line in practice (it did in the run) |
| Bug 2 | Reproduced on the stock binary; the code path | n/a |
| Bug 3 | Reproduced on the stock binary; the code that replaces the error | The exact database error behind each 404 |
| Bug 4 | Reproduced on the stock binary; the missing field | n/a |

## Review and method

Each bug was reviewed by a fresh session that was given the code, the repro and the observations, not my conclusions (bugs 2 and 3 by one reviewer, bugs 1 and 4 by another). Both agreed with the findings. Public GitHub issues and the changelog were checked; the results are in each bug's "Upstream" line.

## Files

- [`workload/`](workload/): the workload that ran (driver, Dockerfile, compose file, launch script, lakeFS-side patch).
- [`repro/`](repro/): repro scripts for bugs 1 to 4.
