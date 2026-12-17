# lakeFS Antithesis Testing - Findings

**Version tested:** v1.88.0 · **Also checked against:** v1.89.0 and master (`182c512d6`, 16 Dec 2026) · **Bugs:** 7 · **Fixed upstream since:** 1

## Summary

We ran two lakeFS v1.88.0 nodes sharing one Postgres under Antithesis, with node kills, pauses, network faults and clock skips, and found **seven bugs**. Each one reproduces locally in a Go unit test that runs inside the lakeFS tree with no database, no server and no Antithesis.

The most severe (1) is a race between a commit and readers of the same branch. For a short window a write that lakeFS acknowledged reads as missing and is left out of listings, and a conditional create (`If-None-Match: *`) can overwrite an object that already exists. Bug 2 takes a whole node down on one garbage-collection request; it was fixed in v1.89.0, which was released while this work was in progress. Bug 3 aborts in-flight requests on every restart and can crash the node on the way down. Bugs 4 to 6 return the wrong HTTP status for conditions a client is expected to retry, and bug 7 is a resource leak.

**By type:** one consistency bug (1), two availability bugs (2, 3), three API-contract bugs (4-6) and one resource leak (7).

**What held.** Apart from bug 1, every data guarantee we checked held in all seven runs: commits and merges were atomic, branches stayed isolated, commits were immutable, merges produced exactly the expected result and detected conflicts, and the S3 gateway agreed with the API. In the runs, no acknowledged write was lost or corrupted: after faults stopped, every acknowledged write was readable from every node in every timeline that recovered. (The overwrite in bug 1 was found in the code and reproduced in a unit test; the workload does not issue conditional writes.)

**Upstream.** Three of the seven are already on the lakeFS tracker: bug 2 is fixed (#10566, PR #10590), and bugs 1 and 3 have open issues (#10571, #10628), though #10571 covers only the listing half of bug 1. We found no report for bugs 4 to 7, or for the read and conditional-write halves of bug 1. Six of the seven are unchanged on master.

## Overview

| # | Type | Issue | Severity | Existing GitHub issue | Fixed in v1.89.0 or master? |
|---|---|---|---|---|---|
| 1 | Consistency | A commit drops sealed staging data while readers still use it: acknowledged writes read as missing, and `If-None-Match: *` can overwrite an existing object | High | [#10571](https://github.com/treeverse/lakeFS/issues/10571) (open) covers listings only | No |
| 2 | Availability | A failed commit lookup during GC prepare crashes the whole server | High | [#10566](https://github.com/treeverse/lakeFS/issues/10566) (closed) | **Yes**, v1.89.0 ([#10590](https://github.com/treeverse/lakeFS/pull/10590)) |
| 3 | Availability | SIGTERM does not drain in-flight requests, and the shutdown that follows can crash the node | Medium | [#10628](https://github.com/treeverse/lakeFS/issues/10628) (open) | No |
| 4 | API contract | Valid credentials get HTTP 401 while the database is failing | Medium | None. [#9539](https://github.com/treeverse/lakeFS/issues/9539) (closed) fixed a different authenticator | No |
| 5 | API contract | Commit or cherry-pick returns 404 "commit not found" although it was applied | Low to medium | None. [#10565](https://github.com/treeverse/lakeFS/issues/10565) (closed) has the same message, different cause | No |
| 6 | API contract | A commit that loses a race returns HTTP 500 `predicate failed` | Low | None | No |
| 7 | Resource leak | The GC local store `gc.db` is never closed or removed | Low | None | No |

**Types:** Consistency means a client sees state the documented model does not allow. Availability means a node exits or drops requests it should have served. API contract means the status code tells the client something false. Severity is our rough ranking by impact on users; the maintainers are better placed to make the final call.

Code references are to v1.88.0. "Local repro" names a folder under [`Unit test reproductions/`](../Unit%20test%20reproductions/); each has a `RUN.md` with the exact command and the output on each version. Every test asserts the correct behaviour, so it fails while the bug is present.

## Bugs

### 1. A commit drops sealed staging data while readers still use it

**Severity:** High · **Type:** Consistency · Transient for reads and listings; permanent for the conditional-write case

**What happens**

A client writes an object and gets a success response. While any commit runs on that branch:

- **Read:** a GET of that object, through the API or the S3 gateway, returns 404 or `NoSuchKey`.
- **List:** a listing of the branch leaves the object out. The call succeeds, so the caller has no sign that the result is incomplete.
- **Conditional create:** an upload with `If-None-Match: *` for a key that already exists succeeds and replaces the existing object. Both creators were told they succeeded.

For reads and listings the object is back a moment later and nothing is lost. The conditional-create case is not transient: the first object's content is replaced.

**Guarantee**

- The API spec says of `If-None-Match`: *"Set to "\*" to atomically allow the upload only if the key has no object yet."* (`api/swagger.yml:78`).
- The [internals page](https://docs.lakefs.io/concepts/internals/) says branches and uncommitted metadata "require strong consistency guarantees", and that sealed tokens are kept "ensuring no staging token and no object are lost due to a failed commit".
- A commit is atomic, so a reader should see the branch either before it (object staged) or after it (object committed). Here the reader sees the object in neither place.
- The accepted design for this code describes the fix: after reading, the reader must "read the branch's existing staging token(s) **again**" and retry if they changed, because "a committer might have already deleted records" (`design/accepted/metadata_kv/index.md`, "Reading/Listing flow"). `Graveler.Get` and `Graveler.List` do not do this.

**Root cause**

`Graveler.Get` dereferences the branch once (`pkg/graveler/graveler.go:1788`) and keeps that snapshot: commit `C0`, staging token `X`, sealed tokens. It then reads the staging token, each sealed token, and finally `C0`.

`Graveler.Commit` seals the branch (`:2289`), builds the new commit `C1`, moves the branch to `C1` with no sealed tokens (`:2377`), and immediately calls `dropTokens` (`:2384`), which reaches `StagingManager.DropAsync` (`pkg/graveler/staging/manager.go:151`). The background cleaner starts deleting `X` at once.

A reader still holding the old snapshot finds `X` empty and `C0` without the key, and returns not found. `List` has the same flaw because its staging iterator reads `X` lazily.

The conditional write goes through `handleUpdate` (`:1902`), which calls `g.Get` to find the current value and then writes to the live staging token. If that `Get` hits the stale snapshot, the existence check passes. The write lands on the current token, so `safeBranchWrite`'s token re-check sees no change and does not retry.

We ruled out the alternatives: there is no branch cache on this path, and `C1` does contain the key afterwards. A control test with the same interleaving and the drop turned into a no-op passes.

**Suggested fix**

Follow the design's reader flow: re-read the branch's staging tokens after the read and retry if they changed. Deferring the drop of sealed tokens would narrow the window but not close it. We did not validate a fix.

- **Evidence:** A dedicated driver rule writes a fresh unique key, waits for the acknowledgement, then commits the branch while four readers read the key on both nodes through the API and the S3 gateway. Its `Always` *"an acknowledged unique write stays readable with its exact value during and right after a commit"* failed 465 times in the 36-hour run and 716 times in the 48-hour run. The general read property *"a read returns the latest acknowledged write or one that overlapped it"* failed 4 to 29 times in each run after the first, and every failure we retrieved of *"an acknowledged write is never lost or altered"* was `found: false` on a single read taken near a commit. The property that checks every acknowledged write after faults stop never failed. The keys are unique, written once and never deleted. The conditional-write case was found by reading the code after Antithesis exposed the race; the workload does not issue conditional writes, so it was not observed in a run.
- **Local repro:** [`Unit test reproductions/readmiss/`](../Unit%20test%20reproductions/readmiss/). Deterministic (30 of 30 runs): a real catalog over in-memory KV, with the reader paused right after it takes its snapshot. Four tests: read, list, the conditional create, and the passing control. A live script, [`round2/repro/repro4_ack_then_commit.py`](../Antithesis%20test%20runs/round2/repro/repro4_ack_then_commit.py), hits the read miss on two stock v1.88.0 nodes in 1 to 3 of 1,000 iterations with no faults.
- **GitHub:** [#10571](https://github.com/treeverse/lakeFS/issues/10571), "Listing a branch during a commit leaves out acknowledged objects" (open, 30 Oct 2026), names `DropAsync` of sealed tokens. It covers listings and a GET that returns old content; it does not report a 404 for a new object or the conditional-write overwrite. No linked PR.
- **Release:** Unchanged in v1.89.0 and on master. The other `dropTokens` call sites (merge, revert, cherry-pick, reset and others) drop tokens the same way; we did not test them.

### 2. A failed commit lookup during GC prepare crashes the whole server

**Severity:** High · **Type:** Availability · Fixed in v1.89.0

**What happens**

`POST /repositories/{repo}/gc/prepare_commits` (and the async variant) builds the list of commits to keep. If loading one commit fails, for example because the database is unreachable at that moment, the process exits with code 2 and every in-flight request on the node is lost.

**Root cause**

`pkg/graveler/retention/active_commits.go:263-264` ends with `if traceErr != nil { return nil, err }`. The `err` there is the outer variable, still nil; the loop's own `err` shadows it. The caller gets a nil iterator and no error. `SaveGarbageCollectionCommits` then ranges over the nil iterator inside a goroutine it spawned (`garbage_collection_manager.go:214`). No `recover` covers that goroutine, so the panic kills the process, not just the request.

- **Evidence:** In the round 3 run `lakefs1` exited with code 2 three times. All three logs show `panic: runtime error: invalid memory address or nil pointer dereference` in `SaveGarbageCollectionCommits.func1`, while Postgres connections were failing.
- **Local repro:** [`Unit test reproductions/gc/`](../Unit%20test%20reproductions/gc/), `repro_gc_prepare_nil_iterator_test.go`. One test checks that a failed lookup returns an error; a second runs the call in a child process and reports the crash.
- **GitHub:** [#10566](https://github.com/treeverse/lakeFS/issues/10566), "gc/prepare_commits crashes the server when a parent commit is missing" (closed), fixed by [#10590](https://github.com/treeverse/lakeFS/pull/10590) (merged 8 Nov 2026), which returns `traceErr`.
- **Release:** Fixed in v1.89.0 (15 Dec 2026). We found it independently on v1.88.0, through a database error and not a missing parent commit. One related weakness remains on master: `NewCommitsMap` never checks `it.Err()` after listing commits (`active_commits.go:57-64`), so a database error partway through the listing silently truncates the commit map. After the fix this no longer crashes, but GC prepare then works from an incomplete map.

### 3. SIGTERM does not drain in-flight requests, and the shutdown can crash the node

**Severity:** Medium · **Type:** Availability · Every restart or deploy

**What happens**

On SIGTERM lakeFS closes its listeners and exits in under a second, logging `Failed shutting down service [0]: context canceled`. Requests in flight, such as uploads, commits and merges, are cut off and the client sees a dropped connection. A request still running while the process tears down can then panic with `pebble: inconsistent reference count`, and the next one crashes the process with SIGSEGV.

**Guarantee**

None is documented. The code states the intent: the function is `gracefulShutdown` and it has a 30-second `gracefulShutdownTimeout` (`cmd/lakefs/cmd/run.go:47`). The docs describe restarts as routine ("upgrading lakeFS from a previous version usually just requires re-deploying with the latest image").

**Root cause**

`gracefulShutdown` waits on `<-ctx.Done()` and then derives its timeout from that same context: `context.WithTimeout(ctx, gracefulShutdownTimeout)` (`cmd/lakefs/cmd/run.go:573-575`). The parent is already cancelled, so `server.Shutdown` returns `context canceled` immediately.

`Run` then returns and its deferred closes run. `Catalog.Close` (`pkg/catalog/catalog.go:3294`) releases the shared Pebble cache (`pkg/graveler/sstable/range_manager.go:183`). A handler that opens a new range after that calls `Cache.Ref()` on a freed cache and panics. That panic leaves the reference count at 1, so the next reader does not panic; it reads the freed cache and the process dies with SIGSEGV.

**Suggested fix**

Derive the timeout from a context that is not cancelled, for example `context.WithTimeout(context.WithoutCancel(ctx), gracefulShutdownTimeout)`. With that one-line change the drain test passes. A handler that outlives the 30-second timeout would still overlap the catalog close.

- **Evidence:** In the 48-hour round 2 run, `Failed shutting down service` was logged 1,277 times, `pebble: inconsistent reference count` 181 times, and the nodes exited with code 2 39 times. On the stock release binary, `repro/repro2_graceful_shutdown.sh` shows lakeFS exiting in 0.19 s with an in-flight upload aborted.
- **Local repro:** [`Unit test reproductions/shutdown/`](../Unit%20test%20reproductions/shutdown/). The drain test calls the real `gracefulShutdown` with a real SIGTERM and a 2-second handler. Two more tests reproduce the Pebble panic and the SIGSEGV after `Catalog.Close`, with and without cgo.
- **GitHub:** [#10628](https://github.com/treeverse/lakeFS/issues/10628), "Graceful shutdown does not wait for in-flight requests" (open, 30 Nov 2026). It names the same line and the same Pebble panic. No linked PR.
- **Release:** `run.go` is unchanged in v1.89.0 and on master.

### 4. Valid credentials get HTTP 401 while the database is failing

**Severity:** Medium · **Type:** API contract · During any database outage or failover

**What happens**

While Postgres is down or resetting connections, requests with correct credentials get `401 {"message":"error authenticating request"}`. The node's log shows the real cause, for example `get user admin: ... postgres get: failed to connect`. Basic auth and JWT tokens are both affected. The S3 gateway has the related flaw one step later: a failed user lookup becomes `AccessDenied` (403).

A 401 tells a client its credentials are wrong, so clients do not retry it. `lakectl` retries only 429, 500 and 503 (`cmd/lakectl/cmd/retry_client.go:102-106`). A brief database outage therefore looks like an authentication failure, to clients and to whoever is debugging it.

**Guarantee**

The code states it. `writeAuthError` carries the comment *"Only internal server errors are returned to the client to allow retries"* (`pkg/api/auth_middleware.go:151`). A database error inside a request handler does return 500.

**Root cause**

`writeAuthError` (`pkg/api/auth_middleware.go:149-158`) returns 500 only for `auth.ErrInternalServerError`. Nothing in v1.88.0 produces that error: the authenticator passes database errors up unchanged (`pkg/auth/authenticator.go:37-39`, `pkg/auth/basic_service.go:163-167`), so every one of them falls through to 401. The remote authenticator fixed in #9540 did wrap its errors that way, but it is no longer in the tree, so the 500 branch is dead code.

**Suggested fix**

Return 5xx for any authentication error that is not a rejection (unknown user, bad secret, invalid token). [`Unit test reproductions/dberrors/candidate_fix.patch`](../Unit%20test%20reproductions/dberrors/candidate_fix.patch) does this and makes the test pass.

- **Evidence:** In the round 3 run, 245 failing assertion evaluations across ten properties (tags, branch delete, GC rules, revert, cherry-pick) were this 401, each on a request with valid credentials. The live script `round3/repro/repro5_db_outage_status_codes.py` counted 481 such 401s in 60 seconds of Postgres restarts on the stock binary.
- **Local repro:** [`Unit test reproductions/dberrors/`](../Unit%20test%20reproductions/dberrors/), `repro_auth_db_error_test.go`. It fails one credential lookup with a Postgres connection error and expects a 5xx. Controls: a healthy database gives 200, a wrong secret gives 401.
- **GitHub:** None for this path. [#9539](https://github.com/treeverse/lakeFS/issues/9539) reported the same symptom for the remote authenticator (v1.69) and was fixed there by #9540.
- **Release:** Unchanged in v1.89.0 and on master.

### 5. Commit or cherry-pick returns 404 "commit not found" although it was applied

**Severity:** Low to medium · **Type:** API contract · Needs a database error in a narrow window

**What happens**

A commit or cherry-pick is applied and the branch moves, but the API answers `404 {"message":"commit not found"}`. The client is told a successful write failed. Retrying a plain commit then gets "no changes". Retrying a cherry-pick succeeds and adds a second, empty commit with the same message; data is not applied twice.

**Root cause**

After the write succeeds, `Catalog.Commit` and `Catalog.CherryPick` read the new commit back to build the response and replace **any** error from that read with `graveler.ErrCommitNotFound` (`pkg/catalog/catalog.go:1397-1399` and `1881-1883`). The API maps that to 404 (`pkg/api/controller.go:2791`). A database error in the read-back therefore becomes "not found", and the original error is lost because 404s are logged only at debug level. These are the only two places with this pattern.

**Suggested fix**

Return the read-back error wrapped, not replaced, so it maps to 500. The candidate patch above does this.

- **Evidence:** In the round 3 run, 54 cherry-picks of a commit the driver had just created returned this 404. We replayed one of them in an Antithesis debugging session: at the moment the API returned 404 for a cherry-pick onto branch `w108`, Postgres was shutting down, and the branch's head in the KV store was already a new commit whose metadata carried `cherry-pick-origin`. The cherry-pick had been applied.
- **Local repro:** [`Unit test reproductions/dberrors/`](../Unit%20test%20reproductions/dberrors/), `repro_commit_readback_test.go`. It fails only the first read of the commit that was just written, then shows the branch head moved and the commit is readable.
- **GitHub:** None. [#10565](https://github.com/treeverse/lakeFS/issues/10565) (closed) reports "commit not found" after a cherry-pick, but its cause was cached commit metadata being mutated, fixed by #10592.
- **Release:** Unchanged in v1.89.0 and on master.

### 6. A commit that loses a race returns HTTP 500 `predicate failed`

**Severity:** Low · **Type:** API contract · About half of commits when several clients commit to one branch at once

**What happens**

When two commits race on one branch, the loser can get `500 {"message":"predicate failed: partition=..., key=branches/main"}`, a raw key-value store error. Nothing is written by the losing commit and a retry is safe.

**Guarantee**

The docs allow the losing commit to fail: "another commit is in progress, so the first commit fails and gives the later one a chance to complete". The API spec for `POST .../commits` documents `409`, `412` and `429` responses (`api/swagger.yml:3925-3930`). So the commit may fail, but an expected race should not surface as an internal server error. `lakectl` retries 500s, so it is mostly unaffected; clients that retry only on 409 or 429 are not.

**Root cause**

`Graveler.Commit` seals the staging token with a bare `g.RefManager.BranchUpdate` (`pkg/graveler/graveler.go:2289`), while the very next branch update uses `retryBranchUpdate`. When the compare-and-set loses, `kv.ErrPredicateFailed` is returned as is, and `handleApiErrorCallback` (`pkg/api/controller.go:2770-2870`) has no case for it, so it becomes 500. `Reset`, `ResetPrefix`, `Revert` and `CherryPick` have the same bare call (`:2652`, `:2777`, `:2861`, `:3006`). Merge retries and returns 429 after ten tries.

**Suggested fix**

Use `retryBranchUpdate` for the seal step. With that change both tests pass (160 of 160 concurrent commits return 201).

- **Evidence:** The driver's `Always` *"no API response exposes the raw KV 'predicate failed' error"* failed 210 to 248 times in each 12-hour run and 488 and 699 times in the two longer runs. An assertion placed inside lakeFS, *"commit never fails with a raw KV predicate error"*, failed 475 to 1,500 times per run.
- **Local repro:** [`Unit test reproductions/commit500/`](../Unit%20test%20reproductions/commit500/). One deterministic test injects a single compare-and-set collision. A second runs 160 concurrent commits through the real HTTP handler over in-memory KV: 77 returned 500 on v1.88.0.
- **GitHub:** None found.
- **Release:** Unchanged in v1.89.0 and on master.

### 7. The GC local store `gc.db` is never closed or removed

**Severity:** Low · **Type:** Resource leak

**What happens**

Each GC prepare run opens a local store at `./gc.db`, in the node's working directory, and never closes or deletes it. The store stays open and locked for the life of the process. A second process started in the same working directory, such as another lakeFS instance or `lakefs gc`, fails GC prepare with "Cannot acquire directory lock".

**Root cause**

`NewCommitsMap` takes a `cleanup` argument but never assigns it to the struct's `Cleanup` field (`pkg/graveler/retention/active_commits.go:42-50`), so `Close()` does nothing and the store's close-and-remove function never runs. The path is hard-coded to `"."` (`garbage_collection_manager.go:197`). Concurrent runs in one process share the store; that is harmless, because keys are content-addressed commit IDs.

**Suggested fix**

Assign `Cleanup: cleanup`. With that line both tests pass. A complete fix has to account for concurrent runs in one process, which share the store and would otherwise have it removed underneath them.

- **Evidence:** `gc.db` was present in the root directory of both node containers in the round 3 run, and after every run of `round3/repro/repro7_gc_store_never_cleaned.sh` on the stock binary.
- **Local repro:** [`Unit test reproductions/gc/`](../Unit%20test%20reproductions/gc/), `repro_gc_store_cleanup_test.go`.
- **GitHub:** None found. No documented guarantee is broken; the code's own comment says the map "calls cleanup when closed".
- **Release:** Unchanged in v1.89.0 and on master.

## What we looked at and did not count

These failed in the runs and are not lakeFS bugs, or are not shown to be.

- **GC rules read back different rules (9 evaluations, round 3).** A test artifact. We replayed one case in a debugging session: the node had been frozen by a pause fault for 44.6 s, the driver's earlier rules update had timed out at the client, and lakeFS applied it when the node resumed, overwriting the newer rules. The driver should treat a timed-out update as possibly applied.
- **"Every lakeFS node serves requests again once faults stop" (22 to 97 evaluations per run).** Mostly our setup: lakeFS exits when Postgres is unreachable at startup, which is by design, and our compose file has no restart policy. We did not analyse every case.
- **Exit code 139 and `dash`/`bash` crashes.** These come from the shell wrapper we start lakeFS with, not from lakeFS. We did not find the cause.
- **S3 ETag and content mismatches (first run only).** A bug in our driver's S3 reader, fixed before the second run.
- **Postgres "too many clients already" (round 3).** A limit of our test setup under hard-killed nodes.

## Workload design

Two lakeFS nodes share one Postgres and one blockstore volume. A driver that Antithesis never faults decides what to do, keeps a model of what the repository should contain, and checks every answer against it. It talks to lakeFS only through the public API and the S3 gateway.

```
                   ┌── Faulted by Antithesis: kills, stops, pauses, partitions, throttling, clock skips ──┐
                   │                                                                                      │
┌───────────────┐  │   ┌────────────────────────┐                                                         │
│ driver        │──┼──▶│ lakefs1   API + S3 gw  │──┐     ┌──────────────────────────────┐                 │
│ hegel rules + │  │   └────────────────────────┘  ├────▶│ postgres (KV store)          │                 │
│ model         │  │   ┌────────────────────────┐  │     └──────────────────────────────┘                 │
│ never faulted │──┼──▶│ lakefs2   API + S3 gw  │──┘     shared volume (local blockstore)                 │
└───────────────┘  │   └────────────────────────┘                                                         │
                   └──────────────────────────────────────────────────────────────────────────────────────┘
```

### Components

- **Nodes:** lakeFS built from the `v1.88.0` tag with Antithesis coverage instrumentation, Postgres KV, local blockstore. One assertion is patched into `Graveler.Commit` (`workload/sut/antithesis.patch`); nothing else in lakeFS is changed.
- **Driver:** a Go state machine built on hegel. Antithesis supplies its randomness, so every choice of rule, node, branch, key and timing is something Antithesis can explore and replay. Rules run concurrently.
- **Faults:** the `high_availability` profile, with the driver excluded.

### What the driver does

- **Round 1:** puts and deletes through the API and the S3 gateway, reads checked against a per-key write history, commits, re-reads of old commits, branch-from-commit, and a private flow that builds a branch against an exact model, commits it while a poller watches the committed view, then merges it into an integration branch.
- **Round 2:** adds the commit-race rule behind bug 1.
- **Round 3:** adds tags (create, delete, recreate), revert and cherry-pick against an exact model, branch delete and recreate under the same name, GC rules and GC prepare, and import from a local directory. The three bugs known by then were steered out so they could not mask new ones: commits were serialised per branch, nodes were hard-killed and not sent SIGTERM, and the race rule ran on a separate repository.
- **Final check:** at a random point the driver stops faults, waits for both nodes to answer, and checks that every acknowledged write is visible from every node.

### The properties

- **Commits:** atomic (a reader of the committed view sees none or all of a commit's objects); the committed state is exactly what was staged; commits are immutable; a branch created from a commit equals it.
- **Merges:** atomic; the result is exactly the source's changes; conflicts are detected, nothing is silently overwritten and nothing is applied on conflict; a merge commit has two parents.
- **Isolation:** a write to one branch never appears on another.
- **Reads:** a read returns the latest acknowledged write or one that overlapped it; an acknowledged write is never lost or altered.
- **Gateway:** the S3 gateway and the API list the same committed objects with the same ETags, and the ETag is the MD5 of the body.
- **Tags, revert, cherry-pick, branch recreate, GC retention, import:** as listed under round 3, each against an exact model.
- **After faults stop:** every node serves again, and acknowledged writes and merges are visible from every node.

### What was not covered

Only Postgres KV with the local blockstore was tested. Not covered: real S3 or MinIO storage, blockstore faults, multipart uploads, presigned URLs, hooks, GC deletion (it needs Spark), branch protection, RBAC and other KV backends.

Limits of the passing results: round 3 serialised commits per branch, so it had no commit concurrency. Its tag, revert and branch-delete properties treated a 401 as a definite answer, so during database outages they recorded bug 4 and did not test their own guarantee. The after-faults durability check runs only in timelines where both nodes recovered.

## How we triaged with Antithesis

1. **Start from a failed property.** Each bug first showed up as a failing `Always` in the driver, a failing assertion inside lakeFS, or a node exiting.
2. **Read the failing moment.** Every failure has a run, an input hash and a virtual time. We read the assertion's details and the logs of both nodes and Postgres leading up to it.
3. **Sharpen the property.** The read misses of round 1 were rare (1 to 14 per run) and did not reproduce outside Antithesis. A dedicated rule that aims at the commit window turned them into hundreds of failures per run, and a plain HTTP script then reproduced it on the stock binary.
4. **Replay and inspect.** Antithesis is deterministic, so any moment can be replayed. In a debugging session we stopped at the moment a cherry-pick returned 404, restarted Postgres on that branch of the timeline and read the branch record directly: the cherry-pick had been applied (bug 5). The same session showed that the GC-rules failure was a test artifact, by reading the rules file's contents and modification time at the moment the frozen node resumed.
5. **Trace to code, then to a unit test.** Each root cause was traced in the v1.88.0 source and then reproduced in a Go unit test in the lakeFS tree. A separate review pass, working from the code and not from our conclusions, re-derived each root cause and wrote or re-ran the test.
6. **Steer around known bugs.** Round 3 steered the three known bugs out of the main flow so new ones could surface; it found bugs 2, 4, 5 and 7.

Antithesis runs behind these findings: `09646cf7`, `d6c9c635`, `dca86c7a`, `f55f6721` (12 compute hours each), `673c70b3` (36), `fb33909a` (48), `be03041a` (48), plus one debugging session branched from `be03041a`. About 180 compute hours in total. Triage report links are in the [README](../README.md#the-runs).

## How we checked the tracker and the release

- Searched the lakeFS GitHub issues and pull requests, open and closed, for each bug's error messages and code terms, and read the closest matches.
- Ran every unit test on `v1.88.0`, `v1.89.0` and master (`182c512d6`, fetched 16 Dec 2026).
- Diffed the affected files between v1.88.0 and master. Apart from the fix for bug 2, none of them changed.
