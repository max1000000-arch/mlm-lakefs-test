# Bug 6: commit returns HTTP 500 `predicate failed` (unit repro)

Root cause: `pkg/graveler/graveler.go:2289` (v1.88.0). `Graveler.Commit` seals the staging token with a bare
`g.RefManager.BranchUpdate` instead of `g.retryBranchUpdate`. A KV compare-and-set loss returns `kv.ErrPredicateFailed`
(`pkg/kv/store.go:39`). No case in `handleApiErrorCallback` (`pkg/api/controller.go:2770-2870`) matches it, so the
`default` case returns 500.

## Files
| file | copy to | what it does |
|---|---|---|
| `graveler_repro_commit_predicate_test.go` | `pkg/graveler/repro_commit_predicate_test.go` | Deterministic. Wraps `testutil.RefsFake` and injects exactly one CAS collision into the first `BranchUpdate`. Uses no KV and no server. |
| `api_repro_commit_predicate_test.go` | `pkg/api/repro_commit_predicate_test.go` | Real concurrency over the in-memory stack (mem KV, real ref manager, real HTTP handler through `setupClientWithAdmin`): 20 rounds of 8 concurrent `POST .../commits` with `allow_empty`. Fails on any status other than 201, 409 or 429. |

Both tests assert the correct behaviour, so they FAIL on affected versions.

## Run (from the lakeFS repo root)
    go test ./pkg/graveler/ -run TestReproCommitSealLeaksPredicateFailed -count=1 -v
    go test ./pkg/api/ -run TestReproConcurrentCommitReturns500 -count=1 -v 2>&1 | grep -v '^time='

## Results
| version | graveler test | api test |
|---|---|---|
| v1.88.0 | FAIL `Commit leaked raw kv.ErrPredicateFailed after a single CAS collision ...: predicate failed` | FAIL `map[201:83 500:77]`, 20/20 rounds with a 5xx |
| v1.89.0 | FAIL (same) | FAIL `map[201:63 500:97]`, 20/20 rounds |
| origin/master (182c512d6) | FAIL (same) | FAIL `map[201:78 500:82]`, 20/20 rounds |
| v1.88.0 + the one-line fix below | PASS (3 BranchUpdate calls, err nil) | PASS `map[201:160]` |

The 500 body is `{"message":"predicate failed: partition=repo-..., key=branches/main"}`.
The api test takes about 20-35 s. The first compile of each package takes about 1.5 min.

## Fix used for validation (not upstream)
In `Graveler.Commit`, change the seal call to
`g.retryBranchUpdate(ctx, repository, branchID, func(...){...}, "commit_seal")`.
