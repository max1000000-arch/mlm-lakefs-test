#!/usr/bin/env bash
# Prepares a lakeFS v1.88.0 tree with the Antithesis workload in it, ready to build.
#   ./setup.sh [DIR]    (default: ./lakefs)
# The workload's Dockerfile builds lakeFS from source and expects to live at <lakeFS tree>/antithesis/lakefs.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
dir="${1:-$here/lakefs}"
git clone --quiet --branch v1.88.0 --depth 1 https://github.com/treeverse/lakeFS.git "$dir"
mkdir -p "$dir/antithesis"
cp -r "$here/Antithesis test runs/round1/workload" "$dir/antithesis/lakefs"
echo "Ready. Run locally with: $dir/antithesis/lakefs/scripts/local-run.sh"
