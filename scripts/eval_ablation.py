#!/usr/bin/env python3
"""Run local ablation experiments and aggregate Go Agent Harness results into Markdown tables.

Examples:
  # Run baseline vs full harness on local tasks using DeepSeek
  export OPENAI_BASE_URL="https://api.deepseek.com/v1"
  export OPENAI_API_KEY="sk-..."
  python3 scripts/eval_ablation.py run --presets exp0_baseline,exp3_full

  # Aggregate any results directory (local or Harbor)
  python3 scripts/eval_ablation.py report results/<run_id>
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import shutil
import subprocess
import sys
import tempfile
from collections import Counter, defaultdict
from pathlib import Path
from typing import Any

ROOT = Path(__file__).resolve().parent.parent

PRESETS: dict[str, list[str]] = {
    "exp0_baseline": [],
    "exp1_compaction": ["--enable-compaction"],
    "exp2_guardrails": ["--enable-compaction", "--enable-guardrails"],
    "exp3_full": ["--enable-compaction", "--enable-guardrails", "--enable-verify-gate"],
}


def setup_task_dir(task: dict[str, Any], workdir: Path) -> None:
    for rel, content in task.get("setup_files", {}).items():
        p = workdir / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content, encoding="utf-8")
    if task.get("setup_cmd"):
        subprocess.run(task["setup_cmd"], shell=True, cwd=workdir, check=True)


def run_single(
    binary: Path,
    preset: str,
    task: dict[str, Any],
    out_dir: Path,
    model: str,
    base_url: str,
    max_steps: int,
    timeout_sec: int,
) -> dict[str, Any]:
    out_dir.mkdir(parents=True, exist_ok=True)
    trace_path = out_dir / "trace.jsonl"
    summary_path = out_dir / "summary.json"
    stderr_path = out_dir / "stderr.log"

    workdir = Path(tempfile.mkdtemp(prefix=f"harness_{preset}_{task['id']}_"))
    try:
        setup_task_dir(task, workdir)
        cmd = [
            str(binary),
            "--model", model,
            "--base-url", base_url,
            "--workdir", str(workdir),
            "--max-steps", str(max_steps),
            "--timeout", f"{timeout_sec}s",
            "--trace-out", str(trace_path),
            "--task", task["task"],
            *PRESETS[preset],
        ]
        proc = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=os.environ.copy(),
        )
        stderr_path.write_text(proc.stderr, encoding="utf-8")

        summary: dict[str, Any] = {}
        if proc.stdout.strip():
            try:
                summary = json.loads(proc.stdout)
            except json.JSONDecodeError:
                summary = {"stop_reason": "invalid_json_stdout", "raw_stdout": proc.stdout[:500]}
        else:
            summary = {"stop_reason": f"exit_{proc.returncode}"}

        # Independent ground-truth verification
        verify = subprocess.run(
            task["verify_cmd"],
            shell=True,
            cwd=workdir,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        passed = verify.returncode == 0
        record = {
            "preset": preset,
            "task_id": task["id"],
            "passed": passed,
            "verify_exit_code": verify.returncode,
            "verify_stdout": verify.stdout.strip()[:500],
            "verify_stderr": verify.stderr.strip()[:500],
            "harness_exit_code": proc.returncode,
            **summary,
        }
        summary_path.write_text(json.dumps(record, indent=2, ensure_ascii=False), encoding="utf-8")
        return record
    finally:
        shutil.rmtree(workdir, ignore_errors=True)


def classify_failure(rec: dict[str, Any], trace_path: Path) -> str:
    """Automatic Failure Taxonomy based on summary.json + trace.jsonl."""
    if rec.get("passed"):
        return "passed"
    stop = rec.get("stop_reason", "")
    if stop == "task_timeout":
        return "task_timeout"
    if stop == "token_budget_exceeded":
        return "token_budget_exceeded"
    if stop == "llm_error":
        return "llm_error"
    if rec.get("timeout_count", 0) > 0:
        return "command_timeout"

    events: list[dict[str, Any]] = []
    if trace_path.exists():
        for line in trace_path.read_text(encoding="utf-8").splitlines():
            if line.strip():
                try:
                    events.append(json.loads(line))
                except json.JSONDecodeError:
                    pass

    tool_execs = [e for e in events if e.get("event") == "tool_exec"]
    has_passing_bash = any(
        e.get("tool") == "bash" and not e.get("is_error") and e.get("exit_code", 0) == 0
        for e in tool_execs
    )
    if rec.get("loop_breaker_hits", 0) > 0:
        return "loop_stuck"
    if stop == "max_steps_reached":
        # Check if repeated failing tool calls dominated the trace
        err_sigs = Counter(
            (e.get("tool"), e.get("args")) for e in tool_execs if e.get("is_error")
        )
        if any(cnt >= 3 for cnt in err_sigs.values()):
            return "loop_stuck"
        return "max_steps_reached"
    if stop in ("assistant_stop", "finish_tool") and not has_passing_bash:
        return "premature_stop_unverified"
    return "wrong_solution"


def load_harbor_records(harbor_jobs_dir: Path, job_prefixes: list[str] | None = None) -> list[dict[str, Any]]:
    records: list[dict[str, Any]] = []
    for res_path in sorted(harbor_jobs_dir.glob("*/*/result.json")):
        job_name = res_path.parent.parent.name
        if job_prefixes and not any(job_name.startswith(pref) for pref in job_prefixes):
            continue
        try:
            trial = json.loads(res_path.read_text(encoding="utf-8"))
        except json.JSONDecodeError:
            continue

        agent_summary_path = res_path.parent / "agent" / "summary.json"
        agent_summary: dict[str, Any] = {}
        if agent_summary_path.exists():
            try:
                agent_summary = json.loads(agent_summary_path.read_text(encoding="utf-8"))
            except json.JSONDecodeError:
                pass

        agent_result = trial.get("agent_result") or {}
        meta = agent_result.get("metadata") or {}
        agent_name = (trial.get("agent_info") or {}).get("name") or ""
        preset = meta.get("preset") or (agent_name if agent_name and agent_name != "go-agent-harness" else job_name)
        reward = float(((trial.get("verifier_result") or {}).get("rewards") or {}).get("reward", 0.0))

        # Support both go-agent-harness (summary.json) and built-in Harbor agents like terminus-2 (result.json).
        in_tok = agent_summary.get("prompt_tokens") or agent_result.get("n_input_tokens") or 0
        out_tok = agent_summary.get("completion_tokens") or agent_result.get("n_output_tokens") or 0
        cache_tok = agent_summary.get("cache_hit_tokens") or agent_result.get("n_cache_tokens") or 0
        cost_usd = agent_summary.get("estimated_cost_usd") or agent_result.get("cost_usd") or 0.0
        if not cost_usd and (in_tok or out_tok):
            # Fallback DeepSeek V3 estimate if agent did not report cost_usd
            miss_tok = max(0, in_tok - cache_tok)
            cost_usd = (cache_tok * 0.07 + miss_tok * 0.27 + out_tok * 1.10) / 1_000_000.0
        tot_tok = agent_summary.get("total_tokens") or (in_tok + out_tok)
        dur_ms = agent_summary.get("duration_ms") or 0
        if not dur_ms and trial.get("started_at") and trial.get("finished_at"):
            try:
                t0 = dt.datetime.fromisoformat(trial["started_at"].replace("Z", "+00:00"))
                t1 = dt.datetime.fromisoformat(trial["finished_at"].replace("Z", "+00:00"))
                dur_ms = int((t1 - t0).total_seconds() * 1000)
            except Exception:
                pass

        rec = {
            "preset": preset,
            "job_name": job_name,
            "task_id": trial.get("task_name", res_path.parent.name),
            "passed": reward >= 1.0,
            "reward": reward,
            "prompt_tokens": in_tok,
            "completion_tokens": out_tok,
            "cache_hit_tokens": cache_tok,
            "estimated_cost_usd": cost_usd,
            "total_tokens": tot_tok,
            "duration_ms": dur_ms,
            **{k: v for k, v in agent_summary.items() if k not in ("prompt_tokens", "completion_tokens", "cache_hit_tokens", "estimated_cost_usd", "total_tokens", "duration_ms")},
        }
        rec["failure_category"] = classify_failure(rec, res_path.parent / "agent" / "trace.jsonl")
        records.append(rec)
    return records


def format_report(title: str, records: list[dict[str, Any]]) -> str:
    if not records:
        return f"No records found for {title}\n"

    by_preset: dict[str, list[dict[str, Any]]] = defaultdict(list)
    for r in records:
        by_preset[r["preset"]].append(r)

    lines: list[str] = [
        f"# Ablation Report ({title})",
        "",
        "| Preset | Passed | Pass Rate | Avg Steps | Avg Tokens | Cache Hit % | Total Cost ($) | Avg Latency (s) | Spills | Folds | Loop Hits | Truncs |",
        "| :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |",
    ]

    for preset in sorted(by_preset.keys()):
        items = by_preset[preset]
        n = len(items)
        n_pass = sum(1 for x in items if x.get("passed"))
        avg_steps = sum(x.get("steps", 0) for x in items) / n
        avg_tokens = sum(x.get("total_tokens", 0) for x in items) / n
        tot_prompt = sum(x.get("prompt_tokens", 0) for x in items)
        tot_cache = sum(x.get("cache_hit_tokens", 0) for x in items)
        cache_pct = (tot_cache / tot_prompt * 100.0) if tot_prompt > 0 else 0.0
        tot_cost = sum(x.get("estimated_cost_usd", 0.0) for x in items)
        avg_sec = sum(x.get("duration_ms", 0) for x in items) / n / 1000.0
        spills = sum(x.get("spill_count", 0) for x in items)
        folds = sum(x.get("fold_count", 0) for x in items)
        loop_hits = sum(x.get("loop_breaker_hits", 0) for x in items)
        truncs = sum(x.get("truncated_turns", 0) for x in items)
        lines.append(
            f"| `{preset}` | {n_pass}/{n} | {n_pass/n*100:.1f}% | {avg_steps:.1f} | "
            f"{avg_tokens:.0f} | {cache_pct:.1f}% | ${tot_cost:.4f} | {avg_sec:.1f}s | {spills} | {folds} | {loop_hits} | {truncs} |"
        )

    lines.append("")
    lines.append("## Per-Task Breakdown")
    lines.append("")
    lines.append("| Task | Preset | Passed | Steps | Total Tokens | Stop Reason | Failure Category | Spills | Loop Hits | Verify Rejects | Timeouts |")
    lines.append("| :--- | :--- | :---: | :---: | :---: | :--- | :--- | :---: | :---: | :---: | :---: |")
    for r in sorted(records, key=lambda x: (x["task_id"], x["preset"])):
        status = "PASS" if r.get("passed") else "FAIL"
        lines.append(
            f"| `{r['task_id']}` | `{r['preset']}` | {status} | {r.get('steps', 0)} | "
            f"{r.get('total_tokens', 0)} | `{r.get('stop_reason', '')}` | `{r.get('failure_category', '')}` | "
            f"{r.get('spill_count', 0)} | {r.get('loop_breaker_hits', 0)} | {r.get('verify_gate_rejects', 0)} | {r.get('timeout_count', 0)} |"
        )

    failures = [r for r in records if not r.get("passed")]
    if failures:
        lines.append("")
        lines.append("## Failure Taxonomy")
        counts = Counter((r["preset"], r.get("failure_category", "unknown")) for r in failures)
        for (preset, cat), cnt in counts.most_common():
            lines.append(f"- `{preset}` / `{cat}`: {cnt}")

    return "\n".join(lines) + "\n"


def build_report(results_dir: Path) -> str:
    records: list[dict[str, Any]] = []
    for p in sorted(results_dir.rglob("summary.json")):
        try:
            rec = json.loads(p.read_text(encoding="utf-8"))
        except json.JSONDecodeError:
            continue
        if "preset" not in rec:
            rec["preset"] = p.parent.parent.name
        if "task_id" not in rec:
            rec["task_id"] = p.parent.name
        rec["failure_category"] = classify_failure(rec, p.parent / "trace.jsonl")
        records.append(rec)
    return format_report(results_dir.name, records)


def main() -> int:
    parser = argparse.ArgumentParser(description="Go Agent Harness ablation runner & reporter")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_run = sub.add_parser("run", help="Run local ablation suite")
    p_run.add_argument("--binary", default=str(ROOT / "bin" / "go-harness"))
    p_run.add_argument("--tasks", default=str(ROOT / "scripts" / "local_tasks.json"))
    p_run.add_argument("--presets", default="exp0_baseline,exp3_full", help="Comma-separated presets or 'all'")
    p_run.add_argument("--model", default=os.environ.get("HARNESS_MODEL", "deepseek-chat"))
    p_run.add_argument("--base-url", default=os.environ.get("OPENAI_BASE_URL", "https://api.deepseek.com/v1"))
    p_run.add_argument("--max-steps", type=int, default=15)
    p_run.add_argument("--timeout", type=int, default=180)
    p_run.add_argument("--out-dir", default="")

    p_rep = sub.add_parser("report", help="Aggregate an existing local results directory")
    p_rep.add_argument("results_dir", help="Path to results directory")

    p_hrep = sub.add_parser("report-harbor", help="Aggregate Harbor job directories")
    p_hrep.add_argument("harbor_jobs_dir", help="Path to Harbor jobs directory")
    p_hrep.add_argument("--prefix", default="", help="Optional comma-separated job name prefixes to include")
    p_hrep.add_argument("--out", default="", help="Optional path to save markdown report")

    args = parser.parse_args()

    if args.cmd == "report":
        report = build_report(Path(args.results_dir))
        print(report)
        return 0

    if args.cmd == "report-harbor":
        prefixes = [x.strip() for x in args.prefix.split(",") if x.strip()] or None
        recs = load_harbor_records(Path(args.harbor_jobs_dir), prefixes)
        report = format_report(f"Harbor Terminal-Bench 2.0 ({args.prefix or 'all'})", recs)
        print(report)
        if args.out:
            Path(args.out).write_text(report, encoding="utf-8")
            print(f"Saved report to: {args.out}")
        return 0

    if not os.environ.get("OPENAI_API_KEY"):
        print("error: OPENAI_API_KEY is required", file=sys.stderr)
        return 2

    binary = Path(args.binary)
    if not binary.exists():
        print(f"error: binary not found at {binary}; run `make build` first", file=sys.stderr)
        return 2

    tasks = json.loads(Path(args.tasks).read_text(encoding="utf-8"))
    presets = list(PRESETS.keys()) if args.presets == "all" else [p.strip() for p in args.presets.split(",") if p.strip()]
    for p in presets:
        if p not in PRESETS:
            print(f"error: unknown preset {p!r}; valid: {list(PRESETS.keys())}", file=sys.stderr)
            return 2

    run_id = dt.datetime.now().strftime("%Y%m%d_%H%M%S")
    out_root = Path(args.out_dir) if args.out_dir else ROOT / "results" / run_id
    out_root.mkdir(parents=True, exist_ok=True)

    for preset in presets:
        for task in tasks:
            print(f"[RUN] preset={preset} task={task['id']} ...", flush=True)
            rec = run_single(
                binary=binary,
                preset=preset,
                task=task,
                out_dir=out_root / preset / task["id"],
                model=args.model,
                base_url=args.base_url,
                max_steps=args.max_steps,
                timeout_sec=args.timeout,
            )
            status = "PASS" if rec["passed"] else "FAIL"
            print(
                f"      -> {status} steps={rec.get('steps', 0)} tokens={rec.get('total_tokens', 0)} "
                f"stop={rec.get('stop_reason', '')} duration_ms={rec.get('duration_ms', 0)}",
                flush=True,
            )

    report = build_report(out_root)
    report_path = out_root / "ablation_report.md"
    report_path.write_text(report, encoding="utf-8")
    print("\n" + report)
    print(f"Saved report to: {report_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
