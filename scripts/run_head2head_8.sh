#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PREFIX="${1:-h2h8}"
CONCURRENCY="${HARNESS_CONCURRENCY:-3}"
HARBOR_BIN="${HARBOR_BIN:-$HOME/.local/bin/harbor}"

TASKS=(
  fix-git
  log-summary-date-ranges
  openssl-selfsigned-cert
  git-leak-recovery
  nginx-request-logging
  regex-log
  sqlite-db-truncate
  sanitize-git-repo
)

INCLUDE_ARGS=()
for t in "${TASKS[@]}"; do
  INCLUDE_ARGS+=(--include-task-name "$t")
done

export PYTHONPATH="$ROOT"
export OPENAI_BASE_URL="${OPENAI_BASE_URL:-https://api.deepseek.com/v1}"
export DEEPSEEK_API_KEY="${DEEPSEEK_API_KEY:-${OPENAI_API_KEY:-}}"
export HARNESS_TIMEOUT="${HARNESS_TIMEOUT:-5m}"
export HARNESS_MAX_STEPS="${HARNESS_MAX_STEPS:-35}"
export HARNESS_COMPACTION_MODE="${HARNESS_COMPACTION_MODE:-hybrid}"

echo "============================================================"
echo "[1/3] Running go-agent-harness (exp0_baseline) on 8 tasks"
echo "============================================================"
HARNESS_PRESET=exp0_baseline "$HARBOR_BIN" run \
  --dataset terminal-bench@2.0 \
  "${INCLUDE_ARGS[@]}" \
  --agent harbor_adapter.go_harness_agent:GoHarnessAgent \
  --model deepseek-chat \
  --n-concurrent "$CONCURRENCY" \
  --jobs-dir "$ROOT/results/harbor_jobs" \
  --job-name "${PREFIX}_exp0_baseline" \
  -y

echo "============================================================"
echo "[2/3] Running go-agent-harness (exp3_full) on 8 tasks"
echo "============================================================"
HARNESS_PRESET=exp3_full "$HARBOR_BIN" run \
  --dataset terminal-bench@2.0 \
  "${INCLUDE_ARGS[@]}" \
  --agent harbor_adapter.go_harness_agent:GoHarnessAgent \
  --model deepseek-chat \
  --n-concurrent "$CONCURRENCY" \
  --jobs-dir "$ROOT/results/harbor_jobs" \
  --job-name "${PREFIX}_exp3_full" \
  -y

echo "============================================================"
echo "[3/3] Running official Harbor reference agent (terminus-2) on 8 tasks"
echo "============================================================"
"$HARBOR_BIN" run \
  --dataset terminal-bench@2.0 \
  "${INCLUDE_ARGS[@]}" \
  --agent terminus-2 \
  --model deepseek/deepseek-chat \
  --n-concurrent "$CONCURRENCY" \
  --jobs-dir "$ROOT/results/harbor_jobs" \
  --job-name "${PREFIX}_terminus2" \
  -y

python3 "$ROOT/scripts/eval_ablation.py" report-harbor \
  "$ROOT/results/harbor_jobs" \
  --prefix "${PREFIX}_" \
  --out "$ROOT/results/harbor_jobs/${PREFIX}_report.md"
