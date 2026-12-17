# Unit-test repros

One folder per bug in the [report](../report%20of%20findings/lakefs-antithesis-findings.md). Each test runs inside the lakeFS tree
with no Postgres, no running server and no Antithesis: it uses in-memory KV, mocks, or a wrapper that injects one
error or pauses one goroutine. Each test asserts the correct behaviour, so it **fails while the bug is present**.

```sh
./run.sh            # clones lakeFS v1.88.0 and runs everything
./run.sh v1.89.0    # the same against another tag
./run.sh v1.88.0 /path/to/existing/lakefs/checkout
```

| Bug | Folder | Tests | v1.88.0 | v1.89.0 | master `182c512d6` |
|---|---|---|---|---|---|
| 1. Commit drops sealed staging data under readers | [`readmiss/`](readmiss/) | read, list, `If-None-Match` overwrite, plus a passing control | FAIL | FAIL | FAIL |
| 2. GC prepare crashes the server | [`gc/`](gc/) | `repro_gc_prepare_nil_iterator_test.go` | FAIL | PASS | PASS |
| 3. SIGTERM does not drain; shutdown can crash | [`shutdown/`](shutdown/) | drain test, Pebble panic, SIGSEGV | FAIL | FAIL | FAIL |
| 4. 401 for valid credentials on a database error | [`dberrors/`](dberrors/) | `repro_auth_db_error_test.go` | FAIL | FAIL | FAIL |
| 5. 404 for an applied commit or cherry-pick | [`dberrors/`](dberrors/) | `repro_commit_readback_test.go` | FAIL | FAIL | FAIL |
| 6. Commit race returns 500 `predicate failed` | [`commit500/`](commit500/) | one injected collision; 160 concurrent commits | FAIL | FAIL | FAIL |
| 7. `gc.db` never closed or removed | [`gc/`](gc/) | `repro_gc_store_cleanup_test.go` | FAIL | FAIL | FAIL |

Each folder's `RUN.md` says where to copy the files, the exact `go test` command, and the key output lines on each
version. `dberrors/candidate_fix.patch` is the change we used to confirm that the tests for bugs 4 and 5 pass once
the behaviour is corrected; it is a prototype, not a proposed patch.

Notes:

- Bug 2's second test and bug 3's SIGSEGV test run the crashing code in a child process, so the crash is reported
  as an ordinary test failure.
- Bug 3's Pebble panic and SIGSEGV tests show the mechanism behind the crash. They are not regression tests for a
  `run.go` fix: they fail for as long as the catalog can be closed while a handler still runs.
- The concurrent test for bug 6 takes about 30 seconds.
