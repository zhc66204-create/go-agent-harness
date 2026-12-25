#!/usr/bin/env python3
"""Export sanitized, HuggingFace-ready Agent Trajectories & DPO Preference Pairs.

Reads local tau2-bench evaluation runs from `results/tau2_runs/`, enriches each
trajectory with 6-bucket ground-truth attribution and reference-free process
audit flags (via `tau2_adapter/evaluator.py`), pairs same-task (chosen, rejected)
trajectories for DPO / PRM research, sanitizes all secrets and local host paths,
and writes a complete HuggingFace Datasets directory with YAML Dataset Card.

Usage:
    python3 scripts/export_hf_dataset.py --out-dir hf_dataset
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from collections import Counter, defaultdict
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(REPO_ROOT))

from tau2_adapter.evaluator import _audit_single_process, _classify_gt_failure, is_write_action

# Strict sanitization patterns (secrets + local host paths)
SECRET_PATTERNS = [
    re.compile(r"sk-[A-Za-z0-9_-]{16,}"),
    re.compile(r"(?i)(api[_-]?key|bearer|token)\s*[:=]\s*['\"]?[A-Za-z0-9_\-\.]{20,}['\"]?"),
]
HOST_PATH_RE = re.compile(r"/(?:Users|home)/[A-Za-z0-9._-]+(?:/[^\s\"'`]+)?")

# Curated clean runs to export (skips aborted/empty or partial balance-exhausted runs)
SKIP_RUN_NAMES = {
    "ablate_airline_test20_hooks",
    "ablate_retail_test20_hooks",
    "train_airline15_hooks_v2",
    "train_retail15_hooks_v2",
}


def sanitize_text(text: str) -> str:
    if not text:
        return text
    out = text
    for pat in SECRET_PATTERNS:
        out = pat.sub("[REDACTED_SECRET]", out)
    out = HOST_PATH_RE.sub("/workspace", out)
    return out


def sanitize_obj(obj: Any) -> Any:
    if isinstance(obj, str):
        return sanitize_text(obj)
    if isinstance(obj, list):
        return [sanitize_obj(x) for x in obj]
    if isinstance(obj, dict):
        return {k: sanitize_obj(v) for k, v in obj.items()}
    return obj


def infer_run_meta(run_name: str) -> tuple[str, str, str]:
    """Infer (domain, split, harness_config) from standardized run directory names."""
    low = run_name.lower()
    domain = "unknown"
    for d in ("airline", "retail", "telecom", "banking_knowledge"):
        if d in low:
            domain = d
            break

    split = "full"
    if "train" in low:
        split = "train"
    elif "test" in low:
        split = "test"

    config = "bare"
    if "hooks_v3" in low:
        config = "hooks_v3"
    elif "hooks_v2b" in low or "hooks_v2" in low:
        config = "hooks_v2"
    elif "hooks_v1" in low or low.endswith("_hooks"):
        config = "hooks_v1"
    elif "cs_v4" in low or low.endswith("_v4"):
        config = "domain_tools_v4"
    elif "cs_v3" in low:
        config = "domain_tools_v3"
    elif "cs_v2" in low:
        config = "domain_tools_v2"
    elif "cs_v1" in low or low.endswith("_cs"):
        config = "domain_tools_v1"
    elif "bare" in low or "go_harness" in low:
        config = "bare"

    return domain, split, config


def clean_messages(raw_msgs: list[dict[str, Any]]) -> list[dict[str, Any]]:
    cleaned: list[dict[str, Any]] = []
    for m in raw_msgs or []:
        entry: dict[str, Any] = {"role": m.get("role", "")}
        content = m.get("content")
        if content is not None:
            entry["content"] = sanitize_text(str(content))
        if m.get("tool_calls"):
            tcs = []
            for tc in m["tool_calls"]:
                tcs.append(
                    {
                        "id": tc.get("id", ""),
                        "name": tc.get("name", ""),
                        "arguments": sanitize_obj(tc.get("arguments") or {}),
                    }
                )
            entry["tool_calls"] = tcs
        if m.get("role") == "tool":
            if m.get("id"):
                entry["tool_call_id"] = m["id"]
            if m.get("name"):
                entry["name"] = m["name"]
        cleaned.append(entry)
    return cleaned


def export_dataset(runs_root: Path, out_dir: Path) -> dict[str, Any]:
    data_dir = out_dir / "data"
    data_dir.mkdir(parents=True, exist_ok=True)

    trajectories: list[dict[str, Any]] = []
    by_domain = Counter()
    by_split = Counter()
    by_config = Counter()
    failure_buckets = Counter()
    process_flags_total = Counter()

    for run_dir in sorted(runs_root.iterdir()):
        if not run_dir.is_dir() or run_dir.name in SKIP_RUN_NAMES:
            continue
        sim_path = run_dir / "simulations.json"
        if not sim_path.exists():
            continue

        raw = json.loads(sim_path.read_text(encoding="utf-8"))
        sims = raw.get("simulations") or []
        valid = [s for s in sims if s.get("termination_reason") != "infrastructure_error"]
        if not valid:
            continue

        domain, split, config = infer_run_meta(run_dir.name)
        benchmark = f"tau2-{domain}"

        # Collect batch read tools for reference-free SUSPECT_PREMATURE_TRANSFER detection
        batch_read_tools: set[str] = set()
        for s in valid:
            for m in s.get("messages") or []:
                if m.get("role") == "assistant":
                    for tc in m.get("tool_calls") or []:
                        tn = tc.get("name", "")
                        if tn and not is_write_action(tn) and tn not in ("calculate", "think"):
                            batch_read_tools.add(tn)

        for s in valid:
            tid = str(s.get("task_id", "?"))
            rinfo = s.get("reward_info") or {}
            reward = float(rinfo.get("reward", 0.0) or 0.0)
            passed = reward >= 1.0
            db_check = rinfo.get("db_check") or {}
            db_match = db_check.get("db_match")

            ac_list = rinfo.get("action_checks") or []
            r_hit = sum(1 for a in ac_list if not is_write_action(a["action"]["name"]) and a.get("action_match"))
            r_tot = sum(1 for a in ac_list if not is_write_action(a["action"]["name"]))
            w_hit = sum(1 for a in ac_list if is_write_action(a["action"]["name"]) and a.get("action_match"))
            w_tot = sum(1 for a in ac_list if is_write_action(a["action"]["name"]))

            fbucket, fdetail = (None, None)
            if not passed:
                fbucket, fdetail = _classify_gt_failure(s)
                failure_buckets[fbucket] += 1

            p_issues = _audit_single_process(s, batch_read_tools=batch_read_tools)
            for fl in p_issues["accuracy"] + p_issues["steps"]:
                process_flags_total[fl.split("(")[0]] += 1

            msgs = clean_messages(s.get("messages") or [])
            rec = {
                "id": f"{run_dir.name}__{tid}",
                "benchmark": benchmark,
                "domain": domain,
                "split": split,
                "run_name": run_dir.name,
                "harness_config": config,
                "model": "deepseek-chat",
                "task_id": tid,
                "messages": msgs,
                "reward": reward,
                "passed": passed,
                "db_match": db_match,
                "termination_reason": s.get("termination_reason"),
                "duration_sec": round(float(s.get("duration", 0.0) or 0.0), 2),
                "num_messages": len(msgs),
                "read_actions_hit": r_hit,
                "read_actions_total": r_tot,
                "write_actions_hit": w_hit,
                "write_actions_total": w_tot,
                "failure_bucket": fbucket,
                "failure_detail": sanitize_text(fdetail or "") if fdetail else None,
                "process_accuracy_flags": p_issues["accuracy"],
                "process_step_flags": p_issues["steps"],
            }
            trajectories.append(rec)
            by_domain[domain] += 1
            by_split[split] += 1
            by_config[config] += 1

    # Build same-task (chosen, rejected) DPO / PRM preference pairs
    grouped: dict[tuple[str, str, str], list[dict[str, Any]]] = defaultdict(list)
    for t in trajectories:
        grouped[(t["benchmark"], t["split"], t["task_id"])].append(t)

    chosen_priority = {
        "hooks_v3": 0,
        "hooks_v2": 1,
        "hooks_v1": 2,
        "bare": 3,
        "domain_tools_v3": 4,
        "domain_tools_v2": 5,
        "domain_tools_v1": 6,
        "domain_tools_v4": 7,
    }

    pairs: list[dict[str, Any]] = []
    for (bm, sp, tid), items in sorted(grouped.items()):
        wins = [x for x in items if x["passed"]]
        losses = [x for x in items if not x["passed"]]
        if not wins or not losses:
            continue
        wins.sort(key=lambda x: (chosen_priority.get(x["harness_config"], 99), x["num_messages"]))
        best_win = wins[0]

        # Keep up to 2 distinct failure-bucket rejections per task to maximize signal diversity
        seen_buckets: set[str] = set()
        for loss in sorted(losses, key=lambda x: (0 if x["harness_config"] == "bare" else 1, x["num_messages"])):
            bkey = f"{loss['failure_bucket']}:{loss['harness_config']}"
            if bkey in seen_buckets:
                continue
            seen_buckets.add(bkey)
            pairs.append(
                {
                    "pair_id": f"{bm}__{sp}__{tid}__{best_win['harness_config']}_vs_{loss['harness_config']}",
                    "benchmark": bm,
                    "split": sp,
                    "task_id": tid,
                    "chosen_config": best_win["harness_config"],
                    "rejected_config": loss["harness_config"],
                    "chosen_messages": best_win["messages"],
                    "rejected_messages": loss["messages"],
                    "chosen_num_messages": best_win["num_messages"],
                    "rejected_num_messages": loss["num_messages"],
                    "rejected_failure_bucket": loss["failure_bucket"],
                    "rejected_failure_detail": loss["failure_detail"],
                    "rejected_process_flags": loss["process_accuracy_flags"] + loss["process_step_flags"],
                }
            )
            if len(seen_buckets) >= 2:
                break

    traj_path = data_dir / "trajectories.jsonl"
    pairs_path = data_dir / "preference_pairs.jsonl"
    with traj_path.open("w", encoding="utf-8") as f:
        for t in trajectories:
            f.write(json.dumps(t, ensure_ascii=False) + "\n")
    with pairs_path.open("w", encoding="utf-8") as f:
        for p in pairs:
            f.write(json.dumps(p, ensure_ascii=False) + "\n")

    passed_count = sum(1 for t in trajectories if t["passed"])
    stats = {
        "total_trajectories": len(trajectories),
        "passed_trajectories": passed_count,
        "failed_trajectories": len(trajectories) - passed_count,
        "total_preference_pairs": len(pairs),
        "by_domain": dict(by_domain),
        "by_split": dict(by_split),
        "by_config": dict(by_config),
        "failure_buckets": dict(failure_buckets),
        "process_flags": dict(process_flags_total),
    }

    _write_dataset_card(out_dir / "README.md", stats)
    _verify_zero_leaks(out_dir)
    return stats


def _write_dataset_card(path: Path, stats: dict[str, Any]) -> None:
    dom_rows = "\n".join(f"| `{k}` | {v} |" for k, v in sorted(stats["by_domain"].items()))
    cfg_rows = "\n".join(f"| `{k}` | {v} |" for k, v in sorted(stats["by_config"].items()))
    fb_rows = "\n".join(f"| `{k}` | {v} |" for k, v in sorted(stats["failure_buckets"].items(), key=lambda kv: -kv[1]))

    card = f"""---
license: mit
task_categories:
  - text-generation
  - reinforcement-learning
language:
  - en
tags:
  - agent-trajectories
  - tool-use
  - preference-pairs
  - dpo
  - agent-harness
  - tau2-bench
pretty_name: Go-Agent-Harness Multi-Domain Agent Trajectories & DPO Preference Pairs
configs:
  - config_name: trajectories
    data_files:
      - split: train
        path: data/trajectories.jsonl
  - config_name: preference_pairs
    data_files:
      - split: train
        path: data/preference_pairs.jsonl
---

# Go-Agent-Harness Multi-Domain Trajectories & Preference Pairs

A curated, sanitized dataset of **{stats["total_trajectories"]} multi-turn tool-use agent trajectories** and **{stats["total_preference_pairs"]} same-task (chosen vs. rejected) preference pairs** collected across 3 enterprise customer-service domains (`airline`, `retail`, `telecom`) using [`go-agent-harness`](https://github.com/zhc66204-create/go-agent-harness) on `deepseek-chat` (`temperature=0`).

## Why This Dataset Is Useful

1. **Controlled Harness Ablations (Same Model, Same Environment)**: Compares `bare` harness, explicit local domain tools (`domain_tools_v1..v4`), and domain-agnostic event-driven runtime hooks (`hooks_v1..v3`) under identical model weights (`deepseek-chat`).
2. **Same-Task DPO / PRM Preference Pairs (`data/preference_pairs.jsonl`)**: Automatically pairs winning (`reward=1.0`) and failing (`reward=0.0`) trajectories on the exact same `(benchmark, split, task_id)`, annotated with 6-bucket root-cause taxonomy and reference-free process audit flags.
3. **Reference-Free Process Audit Annotations**: Every trajectory includes automated process-level red flags (e.g., `SUSPECT_ILLEGAL_CANCEL`, `SUSPECT_PREMATURE_TRANSFER`, `UNCONFIRMED_WRITE`, `DUPLICATE_READ_LOOP`) computed without peeking at ground truth.

## Dataset Summary

- **Total Valid Trajectories**: **{stats["total_trajectories"]}** (Passed: {stats["passed_trajectories"]} · Failed: {stats["failed_trajectories"]})
- **Total Same-Task Preference Pairs**: **{stats["total_preference_pairs"]}**
- **Splits**: `{stats["by_split"]}`

### By Domain
| Domain | Trajectories |
| :--- | :---: |
{dom_rows}

### By Harness Config
| Harness Config | Trajectories |
| :--- | :---: |
{cfg_rows}

### Failure Taxonomy (Failed Trajectories)
| Failure Bucket | Count |
| :--- | :---: |
{fb_rows}

## Quick Start

```python
from datasets import load_dataset

# Load full annotated multi-turn trajectories
trajs = load_dataset("json", data_files="data/trajectories.jsonl", split="train")

# Load same-task (chosen, rejected) preference pairs for DPO / PRM
pairs = load_dataset("json", data_files="data/preference_pairs.jsonl", split="train")
print(len(trajs), len(pairs))
```

## Provenance & License

- **Agent Harness**: [`go-agent-harness`](https://github.com/zhc66204-create/go-agent-harness) (MIT License)
- **Upstream Benchmark Environment**: Sierra `tau2-bench` (`airline`, `retail`, `telecom` domains). Intended strictly for open research, agent evaluation, and reproducibility.
- **Sanitization**: All trajectories have been automatically scanned and scrubbed of API keys, tokens, and local host filesystem paths.
"""
    path.write_text(card, encoding="utf-8")


def _verify_zero_leaks(out_dir: Path) -> None:
    forbidden = [re.compile(r"sk-[A-Za-z0-9_-]{16,}"), re.compile(r"/Users/bytedance")]
    for p in out_dir.rglob("*"):
        if not p.is_file():
            continue
        text = p.read_text(encoding="utf-8", errors="ignore")
        for pat in forbidden:
            m = pat.search(text)
            if m:
                raise RuntimeError(f"SECURITY ABORT: sensitive pattern {pat.pattern!r} found in {p}: {m.group(0)[:20]}")


def main() -> None:
    parser = argparse.ArgumentParser(description="Export sanitized HuggingFace agent trajectory dataset")
    parser.add_argument("--runs-root", default=str(REPO_ROOT / "results" / "tau2_runs"))
    parser.add_argument("--out-dir", default=str(REPO_ROOT / "hf_dataset"))
    args = parser.parse_args()

    stats = export_dataset(Path(args.runs_root), Path(args.out_dir))
    print(json.dumps(stats, indent=2, ensure_ascii=False))
    print(f"\nSECURITY_VERIFY_CLEAN -> Exported to {args.out_dir}")


if __name__ == "__main__":
    main()
