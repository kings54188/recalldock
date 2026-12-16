#!/usr/bin/env bash
# Compare identical synthetic benchmarks on base and HEAD on the same runner.
set -euo pipefail
task_tmp="${RUNNER_TEMP:?RUNNER_TEMP must name the CI temporary directory}"
base_ref="${BASE_REF:-}"
if [[ -z "$base_ref" || "$base_ref" =~ ^0+$ ]]; then
  base_ref=HEAD^
fi
git rev-parse --verify "${base_ref}^{commit}" >/dev/null
task_base="${task_tmp:?}/recalldock-bench-base-checkout"
git worktree add --detach "$task_base" "$base_ref"
# Only our benchmark suite is copied into the ephemeral baseline checkout.
cp internal/store/quality_bench_test.go "${task_base:?}/internal/store/quality_bench_test.go"
cp internal/sync/quality_bench_test.go "${task_base:?}/internal/sync/quality_bench_test.go"
python3 -I -B tools/quality.py bench --source-root "$task_base" \
  --record "${task_tmp:?}/ci-bench-base.json" --out "${task_tmp:?}/recalldock-quality-bench-base"
python3 -I -B tools/quality.py bench --baseline "${task_tmp:?}/ci-bench-base.json" \
  --out "${task_tmp:?}/recalldock-quality-bench"
