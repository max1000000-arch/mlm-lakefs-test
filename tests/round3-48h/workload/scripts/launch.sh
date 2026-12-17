#!/bin/bash
# Build, validate and launch in Antithesis. Usage: launch.sh <max-compute-hours> [extra snouty launch flags]
# Check the task's compute budget BEFORE calling this.
set -e
HOURS=${1:?max compute hours}; shift
cd "$(dirname "$0")/../config"
docker compose build
snouty validate .
snouty launch --launcher basic_test --config . \
  --test-name "lakefs-1.88.0-round3" \
  --max-compute-hours "$HOURS" \
  --fault-tolerance high_availability \
  --fault-exclusions '^driver$' \
  --param attrs.workload=lakefs-hegel-go-round3 \
  --param attrs.sut_version=1.88.0 \
  --param attrs.plugin_version=0.3.0 "$@"
