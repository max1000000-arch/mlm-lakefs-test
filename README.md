# lakeFS under deterministic simulation testing inside of Antithesis 

An [Antithesis](https://antithesis.com) workload for **lakeFS v1.88.0**, and the bugs it found. 

Disclaimer: generated w/ Claude in conjunction with Antithesis.

The full write-up is in [`report of findings/`](report%20of%20findings/), as [Markdown](report%20of%20findings/lakefs-antithesis-findings.md) and as a standalone [HTML page](report%20of%20findings/lakefs-antithesis-findings.html).

This is a sample of what Antithesis finds in a few short runs, not an audit of lakeFS. Severity is our rough ranking; the maintainers are better placed to judge it.

**Status against upstream.** We tested v1.88.0; v1.89.0 was released on 15 Dec 2026, while this work was in progress.

- **Already reported and fixed:** bug 2 ([#10566](https://github.com/treeverse/lakeFS/issues/10566), fixed in v1.89.0 by [#10590](https://github.com/treeverse/lakeFS/pull/10590)). We found it independently on v1.88.0.
- **Already reported, still open:** bug 3 ([#10628](https://github.com/treeverse/lakeFS/issues/10628)), and the listing half of bug 1 ([#10571](https://github.com/treeverse/lakeFS/issues/10571)).
- **No report that we could find:** bugs 4 to 7, and the read and conditional-write halves of bug 1.

Six of the seven still reproduce on v1.89.0 and on master (`182c512d6`, 16 Dec 2026).

## Origin

Claude Code wrote this workload and triaged its findings through the `/antithesis:antithesis` skill, starting
from this prompt:

> Project: lakeFS (https://github.com/treeverse/lakeFS), open source, Apache 2.0.
>
> Do the following, working on your own:
>
> 1. Build a workload for the latest lakeFS release. Check the GitHub releases page for the current version and
>    pin it. Run lakeFS WITHOUT Kubernetes: use the Docker image or the release binary with local settings (for
>    example `lakefs run --local-settings`). Do not use Helm charts, operators, or any Kubernetes tooling.
> 2. Test the key guarantees lakeFS makes. First read the lakeFS docs and README and list the guarantees
>    yourself. Do not rely on my list. Expect things like:
>    - commits are atomic
>    - branches are isolated from each other
>    - committed data is immutable and reads at a given commit are consistent
>    - merges detect conflicts correctly and never silently lose data
>    - the S3-compatible gateway and the API behave consistently
>    - concurrent writers, commits and merges behave correctly
> 3. Triage everything you find. Confirm each finding is a real bug in lakeFS, not a bug in the test, the
>    workload, or my environment. Discard anything you cannot confirm and say what you discarded.
> 4. Create a minimal, reproducible repro for every confirmed finding, with exact steps and the lakeFS version.
> 5. Report findings ranked by impact, highest first. For each one give a short description, the guarantee it
>    breaks, and the repro.
>
> Keep going without asking me questions unless you are truly blocked, and show me the project running so I can
> watch.

Two follow-up rounds extended the workload: round 2 chased an unconfirmed lead from round 1, and round 3 added
new areas with the known bugs steered out. A final review pass re-derived every root cause from the code and
wrote the unit tests.

## What we found

Two lakeFS nodes sharing one Postgres, under node kills, pauses, network faults and clock skips, turned up
seven bugs in seven runs (about 180 compute hours). Every one reproduces locally in a Go unit test that runs
inside the lakeFS tree with no database, no server and no Antithesis.

Apart from bug 1, every data guarantee we checked held in all seven runs: atomic commits and merges, branch
isolation, immutable commits, exact merge results with conflict detection, and agreement between the S3 gateway
and the API. In the runs, no acknowledged write was lost or corrupted.

| # | Type | Bug | Severity | How Antithesis found it | Local repro | Upstream |
|---|---|---|---|---|---|---|
| 1 | Consistency | **A commit drops sealed staging data while readers still use it.** For a short window an acknowledged write reads as 404 and is left out of listings, and an `If-None-Match: *` create can overwrite an object that already exists. | High | The `Always` *"an acknowledged unique write stays readable … during and right after a commit"* failed 465 and 716 times in the two round 2 runs. The overwrite was found by reading the code the race pointed to. | [`Unit test reproductions/readmiss/`](Unit%20test%20reproductions/readmiss/), deterministic | [#10571](https://github.com/treeverse/lakeFS/issues/10571) (open) covers listings only. Not fixed. |
| 2 | Availability | **A failed commit lookup during GC prepare crashes the whole server** (nil-pointer panic in a goroutine). Already fixed in v1.89.0. | High | `lakefs1` exited with code 2 three times in round 3, each with the same panic, while Postgres was failing. | [`Unit test reproductions/gc/`](Unit%20test%20reproductions/gc/) | [#10566](https://github.com/treeverse/lakeFS/issues/10566), **fixed in v1.89.0** ([#10590](https://github.com/treeverse/lakeFS/pull/10590)) |
| 3 | Availability | **SIGTERM does not drain in-flight requests**, and the shutdown that follows can panic in Pebble and crash with SIGSEGV. | Medium | In one 48-hour run: 1,277 failed shutdowns, 181 Pebble panics and 39 node crashes. | [`Unit test reproductions/shutdown/`](Unit%20test%20reproductions/shutdown/) | [#10628](https://github.com/treeverse/lakeFS/issues/10628) (open). Not fixed. |
| 4 | API contract | **Valid credentials get HTTP 401 while the database is failing.** Clients, including `lakectl`, do not retry a 401. | Medium | 245 failing evaluations across ten properties in round 3 were this 401 on a correctly signed request. | [`Unit test reproductions/dberrors/`](Unit%20test%20reproductions/dberrors/) | No report for this path. Not fixed. |
| 5 | API contract | **Commit or cherry-pick returns 404 "commit not found" although it was applied.** | Low to medium | 54 cherry-picks in round 3 returned 404. Replaying one in a debugging session showed the branch had already moved to the new commit. | [`Unit test reproductions/dberrors/`](Unit%20test%20reproductions/dberrors/) | No report. Not fixed. |
| 6 | API contract | **A commit that loses a race returns HTTP 500 `predicate failed`**, a raw key-value store error. | Low | The `Always` *"no API response exposes the raw KV 'predicate failed' error"* failed 210 to 699 times in each of the first six runs. | [`Unit test reproductions/commit500/`](Unit%20test%20reproductions/commit500/) | No report. Not fixed. |
| 7 | Resource leak | **The GC local store `gc.db` is never closed or removed**, and its lock is held for the life of the process. | Low | Found while root-causing bug 2; `gc.db` was present in both node containers. | [`Unit test reproductions/gc/`](Unit%20test%20reproductions/gc/) | No report. Not fixed. |

Bugs 2, 4 and 5 share one trigger, a failing database, which Antithesis produced by killing and stopping
Postgres. Bug 1 needs no faults at all: a plain HTTP script reproduces it on two stock v1.88.0 nodes.

**Looked at and not counted:**

- **GC rules read back different rules:** a test artifact. A debugging session showed a rules update the driver had timed out on was applied when a paused node resumed.
- **A node not serving again after faults stop:** mostly our setup, which has no restart policy for a node that exits at startup.
- **Exit code 139 and shell crashes:** from the wrapper script we start lakeFS with, not from lakeFS. Cause not found.

The report has the root cause, code references, a suggested fix and the evidence for each.

## The workload

```
driver ──HTTP API + S3 gateway──▶ lakefs1, lakefs2 ──▶ postgres (KV) + shared volume (local blockstore)
(never faulted)                   (instrumented v1.88.0)
```

- **Nodes:** two lakeFS nodes built from the `v1.88.0` tag with Antithesis coverage instrumentation, sharing one Postgres and one blockstore volume. The only change to lakeFS is one assertion in `Graveler.Commit`.
- **Driver:** a Go state machine built on hegel, with a model of what the repository should hold. It uses only the public API and the S3 gateway, runs its rules concurrently, and is never faulted.
- **Faults:** Antithesis's `high_availability` profile: node kills, stops and pauses, network partitions and delays, CPU throttling and clock skips, on both nodes and on Postgres.
- **Rules:** put, delete and read through both interfaces; commit; merge with and without conflicts; branch from a commit; tags; revert and cherry-pick; branch delete and recreate; GC rules and GC prepare; import.
- **Properties:** commits and merges are atomic and exact; branches are isolated; commits are immutable; conflicts are detected and nothing is applied on conflict; a read returns the latest acknowledged write; the S3 gateway and the API agree; tags, reverts and cherry-picks match an exact model; after faults stop, every acknowledged write is visible from every node.

**Not covered:** real S3 or MinIO storage, blockstore faults, multipart uploads, presigned URLs, hooks, GC deletion, branch protection, RBAC and other KV backends.

## The runs

| Run | Compute hours | Workload | Outcome |
|---|---|---|---|
| 1 (`09646cf7…`) | 12 | Round 1 | Bugs 3 and 6 (248). Read misses, unexplained at the time. Two properties failed from a bug in our driver's S3 reader, fixed for run 2. |
| 2 (`d6c9c635…`) | 12 | Round 1 | Bugs 3 and 6 (234). Read misses (10). Every other data property passed. |
| 3 (`dca86c7a…`) | 12 | Round 1 | Bugs 3 and 6 (210). Read misses (4). |
| 4 (`f55f6721…`) | 12 | Round 1 | Bugs 3 and 6 (244). Read misses (14). |
| 5 (`673c70b3…`) | 36 | Round 2: adds the commit-race rule | The read misses become bug 1 (465). Bugs 3 and 6 (488). |
| 6 (`fb33909a…`) | 48 | Round 2, plus a listing reader | Bug 1 (716). Bugs 3 and 6 (699). |
| 7 (`be03041a…`) | 48 | Round 3: tags, revert, cherry-pick, branch recreate, GC, import; known bugs steered out | Bugs 2, 4, 5 and 7. |

Numbers in brackets are failing evaluations of the bug's property named in the table above. The shutdown failure behind bug 3 was logged 345 to 1,277 times in each of the first six runs. Run numbers are in the table above.

## Repository layout

| Path | Contents |
|---|---|
| [`report of findings/`](report%20of%20findings/) | The findings report (Markdown and HTML) |
| [`Unit test reproductions/`](Unit%20test%20reproductions/) | One folder per bug: Go unit tests, a `RUN.md` with commands and expected output, and `run.sh` to run them all |
| [`Antithesis test runs/round1/`](Antithesis%20test%20runs/round1/) | Round 1 (four 12-hour runs): working notes, the workload (`workload/`), live repros for bugs 3 and 6 (`repro/`), first-pass Python tests (`local-tests/`) |
| [`Antithesis test runs/round2/`](Antithesis%20test%20runs/round2/) | Round 2 (36 h and 48 h runs): driver patches, the live repro for bug 1, working notes |
| [`Antithesis test runs/round3/`](Antithesis%20test%20runs/round3/) | Round 3 (48 h run): the extended workload, live repro scripts, working notes |
| `setup.sh` | Builds a ready-to-use lakeFS tree with the round 1 workload in it |

The round folders are working notes, kept as written. Where they differ from the report, the report is right.

## Running it

**The unit tests.** One command clones lakeFS and runs every repro:

```sh
"Unit test reproductions/run.sh"            # against v1.88.0: every bug test FAILs
"Unit test reproductions/run.sh" v1.89.0    # bug 2's tests PASS, the rest still FAIL
```

Each test asserts the correct behaviour, so a failing test means the bug is present. To run one by hand, see the `RUN.md` in its folder.

**The workload.** The images build from a lakeFS source tree. `setup.sh` clones `treeverse/lakeFS` at `v1.88.0` and copies in `Antithesis test runs/round1/workload/`:

```sh
./setup.sh                                          # creates ./lakefs
lakefs/antithesis/lakefs/scripts/local-run.sh       # build and run locally (no faults)
lakefs/antithesis/lakefs/scripts/launch.sh 12       # launch on Antithesis for 12 compute hours (needs snouty)
```

For round 2, apply the patches in `Antithesis test runs/round2/driver-changes/` to `Antithesis test runs/round1/workload/driver/main.go` first. Round 3's
compose file expects a lakeFS v1.88.0 checkout at `../lakefs-src/src`, next to this repository.

