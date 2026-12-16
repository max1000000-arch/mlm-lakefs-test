# Bug 1: an acknowledged write reads as missing during a commit (unit repro)

File: `repro_read_miss_during_commit_test.go` -> copy to `pkg/graveler/` of a lakeFS checkout (package `graveler_test`).
No Postgres and no server. It builds a real catalog (real Graveler and real ref, staging and committed managers) over the
in-memory KV store (`kvtest.GetStore`) and the `mem` block adapter. It wraps `Graveler.StagingManager`
and `Graveler.CommittedManager` with pause hooks. The tests are deterministic (30 of 30 runs gave the same result).

    cp repro_read_miss_during_commit_test.go <lakefs>/pkg/graveler/
    cd <lakefs> && go test ./pkg/graveler/ -run TestReproReadMissDuringCommit -count=1 -v 2>&1 | grep -v level=

Tests:
- `_Get`: the reader dereferences the branch {C0, X, []} and pauses. The commit runs to completion and X is dropped
  asynchronously. `GetEntry` then returns not found.
- `_List`: the same interleaving for `ListEntries`. The key is missing from the listing.
- `_ControlNoDrop`: the same interleaving, but `DropAsync` is a no-op, so the read succeeds. This shows the drop causes the miss.
  Expected to PASS on every version.
- `_IfNoneMatchOverwrites`: the commit is paused after sealing ({C0, Y, [X]}). A conditional create with
  `If-None-Match: *` (built by `apiutil.BuildConditionFromParams`) dereferences the branch and pauses. The commit then
  completes and drops X. The create succeeds and overwrites the existing object.

Expected output on v1.88.0 (ef369be65). v1.89.0 (713c4a88d) and origin/master (182c512d6) give the same result:

    repro_read_miss_during_commit_test.go:191: acknowledged write "u/acked-object" not readable on branch "main" during concurrent commit: not found
    --- FAIL: TestReproReadMissDuringCommit_Get
    repro_read_miss_during_commit_test.go:213: acknowledged write "u/acked-object" omitted from listing of branch "main" during concurrent commit (got 0 entries)
    --- FAIL: TestReproReadMissDuringCommit_List
    --- PASS: TestReproReadMissDuringCommit_ControlNoDrop
    repro_read_miss_during_commit_test.go:323: If-None-Match:* create of existing key "u/create-once" returned <nil> (want ErrPreconditionFailed); object now has physical address "second" (was "first")
    --- FAIL: TestReproReadMissDuringCommit_IfNoneMatchOverwrites

Captured runs: out-v1.88.0.txt, out-v1.89.0.txt, out-origin-master.txt. Not fixed in v1.89.0 or on master.
None of the 32 commits in v1.88.0..origin/master touches Get, getFromStagingArea, dropTokens or the staging drop.
