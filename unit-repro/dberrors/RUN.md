# Bugs 4 and 5: status codes on a database error (unit repros)

No Postgres, no live server. Both tests wrap the in-memory KV store (pkg/kv/mem via kvtest.GetStore)
and inject `postgres get: failed to connect ...` at one chosen Get.

| File | Copy to (in a lakeFS checkout) | Finding |
|---|---|---|
| repro_auth_db_error_test.go | pkg/api/ | Bug 4: valid credentials get 401 while the database is failing |
| repro_commit_readback_test.go | pkg/catalog/ | Bug 5: an applied commit or cherry-pick is reported as "commit not found" (404) |
| candidate_fix.patch | (git apply) | prototype change used to confirm both tests pass once the behaviour is corrected |

## Commands

    cp repro_auth_db_error_test.go      <lakefs>/pkg/api/
    cp repro_commit_readback_test.go    <lakefs>/pkg/catalog/
    cd <lakefs>
    go test ./pkg/api/     -run TestReproAuthMiddlewareDBErrorIsNot401 -count=1 -v 2>&1 | grep -v '^time='
    go test ./pkg/catalog/ -run TestReproCommitReadBackErrorIsNotCommitNotFound -count=1 -v 2>&1 | grep -v '^time='

## Expected on v1.88.0 (FAIL)

Bug 4 (3 subtests: basic auth with all Gets failing; basic auth with only the user lookup failing; JWT with user lookup failing):

    repro_auth_db_error_test.go:101: HTTP 200
    repro_auth_db_error_test.go:101: HTTP 401 {"message":"error authenticating request"}   (wrong secret, sanity)
    repro_auth_db_error_test.go:101: HTTP 401 {"message":"error authenticating request"}   (DB failing, valid creds)
    repro_auth_db_error_test.go:120: DB failing, VALID credentials: got HTTP 401, want 5xx (retriable); ...
    repro_auth_db_error_test.go:101: HTTP 200                                              (DB recovered)
    --- FAIL: TestReproAuthMiddlewareDBErrorIsNot401

Bug 5:

    ... injected transient error on read-back of [commits/e950...]; Commit returned err=commit not found
    ... branch main head after 'failed' commit = e950... (commit exists)
    ... Commit was applied (head=e950...) but caller got "commit not found", which the API maps to HTTP 404
    ... CherryPick returned err=commit not found
    ... branch main moved e950... -> a696...: cherry-pick applied
    ... CherryPick was applied (...) but caller got "commit not found", which the API maps to HTTP 404
    ... retry of the same cherry-pick: err=<nil>, main head X -> Y (duplicate commit created: true)
    ... duplicate commit "msg-feature" metarange=M, first cherry-pick metarange=M (same content: true)
    --- FAIL: TestReproCommitReadBackErrorIsNotCommitNotFound

(The retry lines are informational: a retry adds a second, EMPTY commit with the same message; data is not applied twice.)

## Results

| Ref | Bug 4 test | Bug 5 test |
|---|---|---|
| v1.88.0 | FAIL (401 x3) | FAIL (commit + cherry-pick) |
| v1.89.0 (713c4a88d) | FAIL, identical | FAIL, identical |
| origin/master (182c512d6, 2026-12-16) | FAIL, identical | FAIL, identical |
| v1.88.0 + candidate_fix.patch | PASS (existing TestAuthMiddleware also PASS) | PASS |

`git log v1.88.0..origin/master -- pkg/api/auth_middleware.go pkg/auth/ pkg/catalog/catalog.go` is empty (shallow clone).
