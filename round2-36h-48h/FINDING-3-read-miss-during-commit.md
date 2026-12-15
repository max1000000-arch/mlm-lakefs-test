# Finding 3 (confirmed): an acknowledged write reads as missing while a commit on the same branch is in flight

**Status:** confirmed on the stock lakeFS v1.88.0 release binary, outside Antithesis. Upgrades the earlier "not confirmed" lead.
**Impact:** transient 404 (API) or NoSuchKey (S3 gateway) for a key whose write was acknowledged and never deleted or overwritten,
read from any node while a commit runs. No data loss: every key was readable afterwards (0 of 1000 unreadable after the loop).
Breaks read-your-writes for clients that write, then read while anyone commits the branch.

**Cause (source reading, `pkg/graveler/graveler.go`, not yet proven by a patch):** `Graveler.Get` dereferences the branch once
(commit, staging token, sealed tokens), then reads staging, each sealed token, then the old commit. `Commit` updates the branch
(new commit, empty `SealedTokens`) and then calls `dropTokens` -> `StagingManager.DropAsync` on the sealed tokens. A reader holding the
old snapshot can find its sealed token already dropped while the key is still not in the old commit's metarange.

**Evidence**
- Antithesis run `673c70b31925e13103176089aeef76a8-69-2` (36 compute hours), new driver rule `RuleCommitRace`: 465 failing and 680
  passing examples of the race assertion, API and S3, both nodes. Almost all misses are the freshly written key, within about 50 ms of the commit start.
- Minimal repro `repro/repro4_ack_then_commit.py` on the stock binary: 2 of 300 and 3 of 1000 iterations with two nodes on shared Postgres,
  1 of 1000 with a single node. Every key readable afterwards.
- Why it is not a test bug: each key is unique, written once, acknowledged (HTTP 2xx or S3 success) before the commit starts, never
  deleted, and no other rule touches `u/` keys. The repro uses plain HTTP calls and no lakeFS-specific harness.

## Addendum: the listing path is affected too
- Repro `MODE=list python3 repro/repro4_ack_then_commit.py` (listing API with the exact key as prefix, stock v1.88.0, two nodes on Postgres):
  2 of 1000 iterations listed without an acknowledged key during a commit; all keys listed afterwards.
- Antithesis run `fb33909a9166331353ddb89d349aca3a-69-2` (48 compute hours, driver copy `workload-stale-reads-2` adds a listing reader):
  race assertion failed 716 times. The failure details do not record whether a listing or a point read hit, so the Antithesis
  count alone does not separate them. The S3 listing path was exercised in Antithesis but not reproduced locally.
