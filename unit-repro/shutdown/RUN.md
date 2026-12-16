# Bug 3: SIGTERM does not drain; shutdown can crash (unit repros)

These tests need no Postgres and no running lakeFS server.

## Files and where to put them
| File | Copy into | Package |
|---|---|---|
| `repro_graceful_shutdown_test.go` | `cmd/lakefs/cmd/` | `cmd` (calls the real unexported `gracefulShutdown`) |
| `repro_cache_use_after_close_test.go` | `pkg/graveler/sstable/` | `sstable_test` |

## Commands (run from the lakeFS repo root)
```
go test ./cmd/lakefs/cmd/ -run TestReproGracefulShutdown -count=1 -v
go test ./pkg/graveler/sstable/ -run TestRepro -count=1 -v      # same result with CGO_ENABLED=0 or 1
```
The first build of `cmd/lakefs/cmd` takes about 2 minutes on a cold cache.

## What each test shows
1. `TestReproGracefulShutdownDrainsInFlightRequest` is the regression test for the bug.
   - It starts an `http.Server` with a handler that takes 2 s.
   - It creates the context with `signal.NotifyContext(SIGINT, SIGTERM)`, the same way `runCmd` does, sends a real SIGTERM to its own process, and calls the real `gracefulShutdown(ctx, srv)`.
   - After `gracefulShutdown` returns it calls `srv.Close()`. This models what `lakefs run` does at that point: the deferred `Close()` calls run, `main` returns, and every open connection is dropped.
   - The test asserts that the in-flight request finished and that the client got a 200.
2. `TestReproRangeReadAfterCatalogClosePanics` shows the mechanism behind the crash. It uses the real `RangeManager` with the same Pebble cache ref sequence as `catalog.New`, then runs `Catalog.Close()` (which closes both managers). A handler that reads a range after that panics with `pebble: inconsistent reference count: 1`. This is the panic seen in Antithesis.
3. `TestReproSecondRangeReadAfterCatalogCloseCrashesProcess` covers the next reader, which runs in a child process. Because the failed `Ref()` left the count at 1, the next reader no longer panics. It reads the freed cache maps, and the process dies with an unrecoverable `fatal error: fault` / `SIGSEGV` in `robinHoodMap.Get`. This happens with both CGO_ENABLED=0 and CGO_ENABLED=1.

Tests 2 and 3 document the consequence. They fail on every version and are not regression tests for a `run.go` fix: the fix is to stop closing the catalog while handlers are still running.

## Expected results
| Version | Test 1 (drain) | Test 2 | Test 3 |
|---|---|---|---|
| v1.88.0 | FAIL: `gracefulShutdown returned after ~0.5ms while a request was still in flight ... server did not drain`; client `EOF`; stderr `Failed shutting down service [0]: context canceled` | FAIL: `pebble: inconsistent reference count: 1` | FAIL: child `exit status 2`, `fatal error: fault [signal SIGSEGV ... addr=0xcbe8]` |
| v1.89.0 | FAIL (same) | FAIL | FAIL |
| origin/master @182c512d6 (2026-12-16) | FAIL (same) | FAIL | FAIL |
| v1.88.0 + one-line fix `context.WithTimeout(context.WithoutCancel(ctx), gracefulShutdownTimeout)` | PASS (returns after ~2.26 s, client 200 "done") | n/a | n/a |

The full v1.88.0 output is in `output-v1.88.0.txt`.
