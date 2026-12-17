#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
N_TASKS="${1:-5}"
PRESETS="${2:-exp0_baseline,exp3_full}"
PREFIX="${3:-tb2_ablation}"
CONCURRENCY="${HARNESS_CONCURRENCY:-2}"
MODEL="${HARNESS_MODEL:-deepseek-chat}"
HARBOR_BIN="${HARBOR_BIN:-$HOME/.local/bin/harbor}"

export PYTHONPATH="$ROOT"
export OPENAI_BASE_URL="${OPENAI_BASE_URL:-https://api.deepseek.com/v1}"
export HARNESS_TIMEOUT="${HARNESS_TIMEOUT:-6m}"
export HARNESS_MAX_STEPS="${HARNESS_MAX_STEPS:-40}"

IFS=',' read -ra PRESET_LIST <<< "$PRESETS"
for preset in "${PRESET_LIST[@]}"; do
  echo "============================================================"
  echo "[HARBOR] Running preset=$preset n_tasks=$N_TASKS model=$MODEL"
  echo "============================================================"
  HARNESS_PRESET="$preset" "$HARBOR_BIN" run \
    --dataset terminal-bench@2.0 \
    --agent harbor_adapter.go_harness_agent:GoHarnessAgent \
    --model "$MODEL" \
    --n-tasks "$N_TASKS" \
    --n-concurrent "$CONCURRENCY" \
    --jobs-dir "$ROOT/results/harbor_jobs" \
    --job-name "${PREFIX}_${preset}" \
    -y
done

python3 "$ROOT/scripts/eval_ablation.py" report-harbor \
  "$ROOT/results/harbor_jobs" \
  --prefix "${PREFIX}_" \
  --out "$ROOT/results/harbor_jobs/${PREFIX}_report.md"
