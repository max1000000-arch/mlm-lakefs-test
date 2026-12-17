#!/usr/bin/env bash
# Runs every unit-test repro against a lakeFS checkout and prints one line per finding.
#   ./run.sh [REF] [DIR]     REF defaults to v1.88.0, DIR to ./lakefs-<REF>
# If DIR does not exist, lakeFS is cloned there at REF. If it exists, it is used as it is.
# Each test asserts the correct behaviour, so FAIL means the bug is present and PASS means it is not.
# Needs git and the Go toolchain lakeFS builds with. The first build of each package takes a few minutes.
set -uo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
ref="${1:-v1.88.0}"
dir="${2:-$here/lakefs-$ref}"

if [ ! -d "$dir" ]; then
  git clone --quiet --branch "$ref" --depth 1 https://github.com/treeverse/lakeFS.git "$dir" || exit 1
fi

cp "$here/commit500/graveler_repro_commit_predicate_test.go" "$dir/pkg/graveler/repro_commit_predicate_test.go"
cp "$here/commit500/api_repro_commit_predicate_test.go"      "$dir/pkg/api/repro_commit_predicate_test.go"
cp "$here/dberrors/repro_auth_db_error_test.go"              "$dir/pkg/api/"
cp "$here/dberrors/repro_commit_readback_test.go"            "$dir/pkg/catalog/"
cp "$here/gc/repro_gc_prepare_nil_iterator_test.go"          "$dir/pkg/graveler/retention/"
cp "$here/gc/repro_gc_store_cleanup_test.go"                 "$dir/pkg/graveler/retention/"
cp "$here/readmiss/repro_read_miss_during_commit_test.go"    "$dir/pkg/graveler/"
cp "$here/shutdown/repro_graceful_shutdown_test.go"          "$dir/cmd/lakefs/cmd/"
cp "$here/shutdown/repro_cache_use_after_close_test.go"      "$dir/pkg/graveler/sstable/"

out="$(mktemp -d)"
cd "$dir" || exit 1
echo "lakeFS $(git describe --tags --always 2>/dev/null) in $dir; full test output in $out"

# name | package | -run pattern
tests=(
  "1 read/list miss during commit|./pkg/graveler/|TestReproReadMissDuringCommit_(Get|List)\$"
  "1 If-None-Match overwrites an existing object|./pkg/graveler/|TestReproReadMissDuringCommit_IfNoneMatchOverwrites\$"
  "1 control: no drop, read succeeds (expect PASS)|./pkg/graveler/|TestReproReadMissDuringCommit_ControlNoDrop\$"
  "2 GC prepare crashes the process|./pkg/graveler/retention/|TestReproGCPrepare"
  "3 SIGTERM does not drain|./cmd/lakefs/cmd/|TestReproGracefulShutdown"
  "3 Pebble panic and SIGSEGV after catalog close|./pkg/graveler/sstable/|TestRepro"
  "4 401 for valid credentials on DB error|./pkg/api/|TestReproAuthMiddlewareDBErrorIsNot401"
  "5 404 for an applied commit or cherry-pick|./pkg/catalog/|TestReproCommitReadBackErrorIsNotCommitNotFound"
  "6 commit leaks predicate failed (one collision)|./pkg/graveler/|TestReproCommitSealLeaksPredicateFailed"
  "6 concurrent commits return 500|./pkg/api/|TestReproConcurrentCommitReturns500"
  "7 gc.db never closed or removed|./pkg/graveler/retention/|TestReproGCStore"
)

i=0
for t in "${tests[@]}"; do
  IFS='|' read -r name pkg pat <<<"$t"
  i=$((i + 1))
  log="$out/$i.log"
  if go test "$pkg" -run "$pat" -count=1 -v >"$log" 2>&1; then res="PASS"; else res="FAIL"; fi
  grep -q -- '^--- \(PASS\|FAIL\)' "$log" || res="ERROR (no test ran, see $log)"
  printf '%-6s %s\n' "$res" "$name"
done
