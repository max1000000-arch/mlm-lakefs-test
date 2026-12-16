# Bugs 2 and 7: GC prepare (unit repros)

Package: `github.com/treeverse/lakefs/pkg/graveler/retention` (in-package tests, `package retention`).
Copy both files into `pkg/graveler/retention/` of a lakeFS checkout, then from the repo root:

    go test ./pkg/graveler/retention/ -run 'TestRepro' -count=1 -v

To run one bug only: `-run TestReproGCPrepare` (bug 2) or `-run TestReproGCStore` (bug 7).

## repro_gc_prepare_nil_iterator_test.go (bug 2: nil iterator, process crash)
- `TestReproGCPrepare_FailedLookupReturnsError`: calls GetGarbageCollectionCommits with a commit getter whose Get fails; asserts an error is returned. Fails cleanly, no panic.
- `TestReproGCPrepare_SaveCommitsDoesNotCrashProcess`: runs SaveGarbageCollectionCommits (code behind `POST /repositories/{repo}/gc/prepare_commits`) in a child process (re-exec of the test binary, helper `TestReproGCPrepareCrashChild`, gated by env `LAKEFS_REPRO_GC_PREPARE_CRASH_CHILD`), because the panic is in a spawned goroutine and would abort the whole test binary. The parent reports the child's death as a normal test failure.

## repro_gc_store_cleanup_test.go (bug 7: gc.db never closed or removed)
- `TestReproGCStore_CommitsMapCloseRunsCleanup`: NewCommitsMap(..., cleanup) then Close(); asserts cleanup ran.
- `TestReproGCStore_RemovedAndUnlockedAfterRun`: full GetGarbageCollectionCommits run in a temp dir, iterator drained; asserts `<dir>/gc.db` is gone and that a second badger instance can open the path (i.e. the directory lock was released).

## Results
| Ref | Bug 2 tests | Bug 7 tests |
|---|---|---|
| v1.88.0 | FAIL | FAIL |
| v1.89.0 (713c4a88d) | PASS | FAIL |
| origin/master (182c512d6, 2026-12-16) | PASS | FAIL |

Expected v1.88.0 key lines:

    repro_gc_prepare_nil_iterator_test.go:55: BUG: GetGarbageCollectionCommits returned nil error with iterator nil=true after a failed commit lookup
    repro_gc_prepare_nil_iterator_test.go:79: BUG: GC prepare with a failing commit lookup killed the process (exit status 2)
          panic: runtime error: invalid memory address or nil pointer dereference
          in goroutine: github.com/treeverse/lakefs/pkg/graveler/retention.(*GarbageCollectionManager).SaveGarbageCollectionCommits.func1()
    repro_gc_store_cleanup_test.go:64: BUG: CommitsMap.Close() did not call the cleanup passed to NewCommitsMap (Cleanup field never set)
    repro_gc_store_cleanup_test.go:94: BUG: GC local store .../gc.db still exists after the run (stat err=<nil>)
    repro_gc_store_cleanup_test.go:100: BUG: GC local store .../gc.db is still open/locked after the run: Cannot acquire directory lock on ".../gc.db".  Another process is using this Badger database. ...

v1.89.0 and master: both bug 2 tests PASS (fixed by e86d14569 "Fix prepare GC commits crash when fetching a parent commit fails (#10590)"); the bug 7 failures are identical to v1.88.0.

Sanity check: adding `Cleanup: cleanup,` to the struct literal in NewCommitsMap (active_commits.go:44-50) makes both bug 7 tests pass and the rest of the package's tests still pass.
