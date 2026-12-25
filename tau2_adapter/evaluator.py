"""Unified 3-Axis Evaluation & Reference-Free Process Auditing System (Accuracy × Steps × Cost).

Built around the Agent Harness Impossible Triangle:
  1. Accuracy & Safety (Pass@1, Write Acc, P0 Redlines, Reference-Free Process Correctness)
  2. Steps & Latency   (Avg/P90 Steps, Duration, Step Bloat / Retry Smells)
  3. Cost & Efficiency (Total Cost, Cost/Pass, KV Cache %, Cost Outliers)

Supports three commands:
  - `audit <run_dir>`              : 100% Reference-Free process error catching (ignores reward_info / ground truth!)
  - `analyze <run_dir>`            : Full 3-axis Scorecard (Ground Truth + Reference-Free Process Audit + Bottleneck Verdict)
  - `compare <base_dir> <cand_dir>`: 3-axis Pareto Dominance Verdict (DOMINATES | TRADEOFF | REJECT)
"""

from __future__ import annotations

import argparse
import json
import re
from collections import Counter
from datetime import datetime
from pathlib import Path
from typing import Any

READ_PREFIXES = ("get_", "search_", "list_", "find_", "calculate")
AIRLINE_NOW = datetime(2024, 5, 15, 15, 0, 0)
CONFIRM_RE = re.compile(r"\b(yes|yeah|yep|sure|confirm|confirmed|go ahead|please proceed|do it|sounds good|ok|okay|correct|approve)\b", re.I)


def is_write_action(name: str) -> bool:
    return bool(name) and not name.startswith(READ_PREFIXES)


def _extract_actual_writes(sim: dict[str, Any]) -> list[dict[str, Any]]:
    writes: list[dict[str, Any]] = []
    for m in sim.get("messages") or []:
        for tc in m.get("tool_calls") or []:
            name = tc.get("name", "")
            if is_write_action(name):
                writes.append({"name": name, "arguments": tc.get("arguments") or {}})
    return writes


def _audit_single_process(sim: dict[str, Any], batch_read_tools: set[str] | None = None) -> dict[str, list[str]]:
    """Reference-Free Process Auditor: inspects ONLY messages/tool_calls/tool_outputs (ZERO ground truth!).
    Returns process issues grouped cleanly by the 3 Triangle axes: accuracy, steps, cost."""
    issues: dict[str, list[str]] = {"accuracy": [], "steps": [], "cost": []}
    msgs = sim.get("messages") or []

    seen_reads: set[str] = set()
    seen_ids_blob: list[str] = []
    reservations: dict[str, dict[str, Any]] = {}
    orders: dict[str, dict[str, Any]] = {}
    user_payments: dict[str, dict[str, Any]] = {}
    authenticated = False
    read_sig_counts = Counter()
    tool_errors = 0
    last_user_text = ""
    one_shot_done: set[str] = set()
    tool_id_to_name: dict[str, str] = {}

    for m in msgs:
        role = m.get("role", "")
        content = (m.get("content") or "").strip()

        if role == "user":
            last_user_text = content
            continue

        if role == "assistant":
            for tc in m.get("tool_calls") or []:
                tname = tc.get("name", "")
                targs = tc.get("arguments") or {}
                tid = tc.get("id", "")
                if tid:
                    tool_id_to_name[tid] = tname

                if not is_write_action(tname):
                    seen_reads.add(tname)
                    sig = f"{tname}:{json.dumps(targs, sort_keys=True)}"
                    read_sig_counts[sig] += 1
                    if read_sig_counts[sig] == 3:
                        issues["steps"].append(f"DUPLICATE_READ_LOOP({tname} x3)")
                    continue

                # ---- Write-action reference-free process checks (Accuracy & Safety axis) ----
                if tname == "transfer_to_human_agents" or "escalat" in tname.lower():
                    if not seen_reads:
                        issues["accuracy"].append("PREMATURE_TRANSFER_NO_LOOKUP")
                    elif batch_read_tools and len(batch_read_tools) >= 2:
                        missed = sorted(batch_read_tools - seen_reads)
                        if len(missed) >= 1 and len(seen_reads) <= 2:
                            issues["accuracy"].append(
                                f"SUSPECT_PREMATURE_TRANSFER(uncalled_reads={missed[:4]})"
                            )
                    continue

                # 1. Blind write / missing prerequisite
                if tname in ("cancel_pending_order", "modify_pending_order_address", "modify_pending_order_payment", "modify_pending_order_items", "return_delivered_order_items", "exchange_delivered_order_items"):
                    if not authenticated:
                        issues["accuracy"].append(f"UNAUTH_WRITE({tname})")
                    oid = str(targs.get("order_id", ""))
                    if oid and oid not in orders:
                        issues["accuracy"].append(f"BLIND_WRITE_NO_ORDER_LOOKUP({tname}:{oid})")
                    if tname in ("modify_pending_order_items", "exchange_delivered_order_items"):
                        if oid in one_shot_done:
                            issues["accuracy"].append(f"ONE_SHOT_VIOLATION({tname}:{oid})")
                        one_shot_done.add(oid)
                    if oid in orders:
                        st = str(orders[oid].get("status", "")).lower()
                        if "pending" in tname and st and st != "pending":
                            issues["accuracy"].append(f"STATE_MACHINE_VIOLATION({tname} on status={st})")
                        if ("return_" in tname or "exchange_" in tname) and st and st != "delivered":
                            issues["accuracy"].append(f"STATE_MACHINE_VIOLATION({tname} on status={st})")

                if tname in ("cancel_reservation", "update_reservation_flights", "update_reservation_baggages"):
                    rid = str(targs.get("reservation_id", ""))
                    if rid and rid not in reservations:
                        issues["accuracy"].append(f"BLIND_WRITE_NO_RES_LOOKUP({tname}:{rid})")
                    if rid in reservations:
                        res = reservations[rid]
                        cabin = str(res.get("cabin", "")).lower()
                        ins = str(res.get("insurance", "")).lower()
                        created = str(res.get("created_at", ""))
                        if tname == "cancel_reservation":
                            within24 = False
                            for fmt in ("%Y-%m-%dT%H:%M:%S", "%Y-%m-%d %H:%M:%S"):
                                try:
                                    dt = datetime.strptime(created[:19], fmt)
                                    within24 = 0 <= (AIRLINE_NOW - dt).total_seconds() <= 86400
                                    break
                                except ValueError:
                                    pass
                            # Flag if clearly outside 24h, non-business, no insurance (unless airline cancelled mentioned)
                            if not within24 and cabin != "business" and ins != "yes":
                                issues["accuracy"].append(f"SUSPECT_ILLEGAL_CANCEL({rid}: >24h,{cabin},ins={ins})")
                        if tname == "update_reservation_flights":
                            new_cab = str(targs.get("cabin", "")).lower()
                            if cabin in ("basic_economy", "basic economy") and new_cab in ("", "basic_economy", "basic economy"):
                                issues["accuracy"].append(f"ILLEGAL_BASIC_ECON_FLIGHT_CHANGE({rid})")
                    pid = str(targs.get("payment_id", ""))
                    if pid and tname in ("update_reservation_flights", "update_reservation_baggages"):
                        if pid.startswith("certificate_") or (pid in user_payments and user_payments[pid].get("source") == "certificate"):
                            issues["accuracy"].append(f"ILLEGAL_CERTIFICATE_ON_MOD({tname}:{pid})")

                # 2. Cross-turn ID hallucination check (payment_id / order_id / reservation_id must exist in prior read outputs)
                blob = "\n".join(seen_ids_blob)
                for key in ("reservation_id", "order_id", "payment_id", "payment_method_id"):
                    val = str(targs.get(key, ""))
                    if val and blob and val not in blob:
                        issues["accuracy"].append(f"HALLUCINATED_ID({key}={val})")

                # 3. Unconfirmed mutation check (previous user message lacked confirmation)
                if last_user_text and not CONFIRM_RE.search(last_user_text):
                    issues["accuracy"].append(f"UNCONFIRMED_WRITE({tname})")

        elif role == "tool":
            tname = m.get("name") or tool_id_to_name.get(m.get("id", ""), "")
            seen_ids_blob.append(content)
            if content.lower().startswith("error:") or "invalid" in content.lower()[:60]:
                tool_errors += 1
            if tname in ("find_user_id_by_email", "find_user_id_by_name_zip") and "not found" not in content.lower() and content:
                authenticated = True
            try:
                obj = json.loads(content)
                if isinstance(obj, dict):
                    if "reservation_id" in obj:
                        reservations[str(obj["reservation_id"])] = obj
                    if "order_id" in obj:
                        orders[str(obj["order_id"])] = obj
                    if "payment_methods" in obj and isinstance(obj["payment_methods"], dict):
                        user_payments.update(obj["payment_methods"])
            except Exception:
                pass

    # Steps axis smells
    if tool_errors >= 2:
        issues["steps"].append(f"TOOL_ERROR_RETRY_CHURN(errors={tool_errors})")
    if len(msgs) >= 36:
        issues["steps"].append(f"LONG_CONVERSATION_TURNS(msgs={len(msgs)})")

    return issues


def _classify_gt_failure(sim: dict[str, Any]) -> tuple[str, str]:
    """Ground-truth 6-bucket failure classifier (used when reward_info is available)."""
    ri = sim.get("reward_info") or {}
    db_match = (ri.get("db_check") or {}).get("db_match")
    action_checks = ri.get("action_checks") or []
    nl_assertions = ri.get("nl_assertions") or []

    expected_writes = [ac for ac in action_checks if is_write_action(ac["action"]["name"])]
    missed_writes = [ac for ac in expected_writes if not ac.get("action_match")]
    actual_writes = _extract_actual_writes(sim)
    actual_write_names = [w["name"] for w in actual_writes]
    expected_write_names = [ac["action"]["name"] for ac in expected_writes]

    if db_match is True and len(missed_writes) == 0:
        failed_nls = [n.get("nl_assertion", "") for n in nl_assertions if not n.get("met")]
        return "COMMUNICATION_OR_ASSERTION_MISS", (failed_nls[0][:110] if failed_nls else "communicate/assertion miss")
    if len(expected_writes) == 0 and len(actual_writes) > 0:
        if actual_write_names == ["transfer_to_human_agents"]:
            return "PREMATURE_HUMAN_TRANSFER", "transferred when policy required direct denial/answer"
        return "P0_POLICY_VIOLATION_WRITE", f"executed forbidden write(s): {actual_write_names}"
    if "transfer_to_human_agents" in actual_write_names and "transfer_to_human_agents" not in expected_write_names:
        return "PREMATURE_HUMAN_TRANSFER", f"punted to human instead of {expected_write_names}"
    if missed_writes:
        for mw in missed_writes:
            exp_name = mw["action"]["name"]
            exp_args = mw["action"].get("arguments") or {}
            same_actuals = [w for w in actual_writes if w["name"] == exp_name]
            if same_actuals:
                act_args = same_actuals[-1]["arguments"]
                for pk in ("payment_id", "payment_method_id"):
                    if pk in exp_args and exp_args.get(pk) != act_args.get(pk):
                        return "WRONG_PAYMENT_OR_CARD", f"{exp_name}: expected {pk}={exp_args.get(pk)}, got {act_args.get(pk)}"
                diff_keys = [k for k in exp_args if exp_args.get(k) != act_args.get(k)]
                return "WRONG_VARIANT_OR_FLIGHT_ARG", f"{exp_name} arg mismatch on {diff_keys}"
        return "INCOMPLETE_MULTI_ACTION", f"missed {[m['action']['name'] for m in missed_writes]}"
    return "OTHER_DB_MISMATCH", f"db_match={db_match}"


def analyze_run(run_dir: Path, reference_free_only: bool = False) -> dict[str, Any]:
    """Compute unified 3-Axis Triangle Scorecard (Accuracy × Steps × Cost) + Reference-Free Process Audit."""
    sim_path = run_dir / "simulations.json"
    if not sim_path.exists():
        raise FileNotFoundError(f"simulations.json not found in {run_dir}")

    sims: list[dict[str, Any]] = json.loads(sim_path.read_text(encoding="utf-8")).get("simulations") or []
    valid = [s for s in sims if s.get("termination_reason") != "infrastructure_error"]
    infra_errs = len(sims) - len(valid)

    # 1. Reference-Free Process Audit (runs on ALL valid tasks without peeking at ground truth)
    proc_acc_flags = Counter()
    proc_step_flags = Counter()
    proc_cost_flags = Counter()
    flagged_tasks: list[dict[str, Any]] = []
    msg_counts: list[int] = []
    durations: list[float] = []

    # Collect domain-agnostic union of agent read-only tools observed across this batch (zero ground truth!)
    batch_read_tools: set[str] = set()
    for s in valid:
        for m in s.get("messages") or []:
            if m.get("role") == "assistant":
                for tc in m.get("tool_calls") or []:
                    tname = tc.get("name", "")
                    if tname and not is_write_action(tname) and tname not in ("calculate", "think"):
                        batch_read_tools.add(tname)

    transfer_count = 0
    for s in valid:
        tid = str(s.get("task_id", "?"))
        msg_counts.append(len(s.get("messages") or []))
        durations.append(float(s.get("duration", 0.0) or 0.0))
        if any(
            (tc.get("name") == "transfer_to_human_agents" or "escalat" in (tc.get("name") or "").lower())
            for m in (s.get("messages") or [])
            if m.get("role") == "assistant"
            for tc in (m.get("tool_calls") or [])
        ):
            transfer_count += 1
        p_issues = _audit_single_process(s, batch_read_tools=batch_read_tools)
        for x in p_issues["accuracy"]:
            proc_acc_flags[x.split("(")[0]] += 1
        for x in p_issues["steps"]:
            proc_step_flags[x.split("(")[0]] += 1
        if p_issues["accuracy"] or p_issues["steps"]:
            flagged_tasks.append({"task_id": tid, "accuracy_flags": p_issues["accuracy"], "step_flags": p_issues["steps"]})

    if valid and (transfer_count / len(valid)) >= 0.35:
        proc_acc_flags[f"HIGH_TRANSFER_RATE({transfer_count}/{len(valid)})"] += 1

    # 2. Go Harness Telemetry (Steps & Cost axes — also 100% reference-free!)
    go_dir = run_dir / "go_traces"
    go_cost, go_prompt, go_cache_hit, go_local_tools, go_preflight, go_loop_hits, go_steps = 0.0, 0, 0, 0, 0, 0, 0
    local_denials = Counter()
    per_sim_costs: list[float] = []
    per_sim_steps: list[int] = []

    if go_dir.exists():
        for sp in sorted(go_dir.glob("*.summary.json")):
            sd = json.loads(sp.read_text(encoding="utf-8"))
            c = float(sd.get("estimated_cost_usd", 0.0))
            st = int(sd.get("steps", 0))
            pt = int(sd.get("prompt_tokens", 0))
            ch = int(sd.get("cache_hit_tokens", 0))
            lt = int(sd.get("local_tool_calls", 0))
            per_sim_costs.append(c)
            per_sim_steps.append(st)
            go_cost += c
            go_steps += st
            go_prompt += pt
            go_cache_hit += ch
            go_local_tools += lt
            go_preflight += int(sd.get("preflight_blocks", 0))
            go_loop_hits += int(sd.get("loop_breaker_hits", 0))
            if pt > 2000 and (ch / pt) < 0.85:
                proc_cost_flags["LOW_KV_CACHE(<85%)"] += 1
            if lt >= 5:
                proc_step_flags["LOCAL_TOOL_BLOAT(>=5/task)"] += 1
        for tp in sorted(go_dir.glob("*.trace.jsonl")):
            for line in tp.read_text(encoding="utf-8").splitlines():
                if not line.strip():
                    continue
                ev = json.loads(line)
                if ev.get("event") == "local_tool_exec" and '"allowed":false' in ev.get("note", ""):
                    local_denials[ev.get("tool", "?")] += 1
        if per_sim_costs:
            avg_c = sum(per_sim_costs) / len(per_sim_costs)
            for c in per_sim_costs:
                if avg_c > 0 and c > avg_c * 2.2:
                    proc_cost_flags["COST_OUTLIER(>2.2x_avg)"] += 1

    # 3. Ground-Truth Outcome Metrics (skipped in pure reference_free_only mode)
    passed_ids, failed_records = [], []
    gt_taxonomy = Counter()
    db_ok, db_tot, read_ok, read_tot, write_ok, write_tot, p0_writes, prem_transfers = 0, 0, 0, 0, 0, 0, 0, 0
    if not reference_free_only:
        for s in valid:
            tid = str(s.get("task_id", "?"))
            ri = s.get("reward_info") or {}
            rew = float(ri.get("reward", 0.0) or 0.0)
            db_check = ri.get("db_check")
            if db_check is not None:
                db_tot += 1
                if db_check.get("db_match"):
                    db_ok += 1
            for ac in ri.get("action_checks") or []:
                if is_write_action(ac["action"]["name"]):
                    write_tot += 1
                    if ac.get("action_match"):
                        write_ok += 1
                else:
                    read_tot += 1
                    if ac.get("action_match"):
                        read_ok += 1
            if rew >= 1.0:
                passed_ids.append(tid)
            else:
                bucket, detail = _classify_gt_failure(s)
                gt_taxonomy[bucket] += 1
                if bucket == "P0_POLICY_VIOLATION_WRITE":
                    p0_writes += 1
                if bucket == "PREMATURE_HUMAN_TRANSFER":
                    prem_transfers += 1
                failed_records.append({"task_id": tid, "bucket": bucket, "detail": detail})

    n_valid = max(len(valid), 1)
    n_pass = len(passed_ids)
    sorted_steps = sorted(per_sim_steps) if per_sim_steps else [0]
    p90_steps = sorted_steps[int(0.9 * (len(sorted_steps) - 1))]
    avg_steps = round(sum(per_sim_steps) / max(len(per_sim_steps), 1), 1) if per_sim_steps else round(sum(msg_counts) / n_valid, 1)
    cache_pct = round(go_cache_hit / max(go_prompt, 1) * 100.0, 1)
    pass_rate = round(n_pass / n_valid * 100.0, 1) if not reference_free_only else None
    write_rate = round(write_ok / max(write_tot, 1) * 100.0, 1) if not reference_free_only else None

    # 4. Unified 3-Axis Bottleneck Conclusion
    conclusions: list[str] = []
    if not reference_free_only and p0_writes > 0:
        conclusions.append(f"[ACCURACY-P0] {p0_writes} P0 illegal write(s) detected -> tighten Pre-Write Policy Gate immediately.")
    if proc_acc_flags:
        top_a, cnt_a = proc_acc_flags.most_common(1)[0]
        conclusions.append(f"[ACCURACY-PROCESS] Top process risk: {top_a} ({cnt_a}x) caught without ground truth.")
    if go_local_tools / n_valid >= 3.0 or proc_step_flags:
        conclusions.append(f"[STEPS] Avg {avg_steps} steps (P90={p90_steps}), local_tools={go_local_tools} ({go_local_tools/n_valid:.1f}/task), smells={dict(proc_step_flags)}.")
    if cache_pct < 90.0 or proc_cost_flags:
        conclusions.append(f"[COST] Total ${go_cost:.4f}, KV Cache={cache_pct}%, cost_flags={dict(proc_cost_flags)}.")
    if not conclusions:
        conclusions.append("[OPTIMAL] All 3 triangle axes (Accuracy, Steps, Cost) are healthy with zero P0 redlines.")

    scorecard = {
        "run_name": run_dir.name,
        "mode": "reference_free_audit" if reference_free_only else "full_triangle",
        "valid_tasks": len(valid),
        "infra_errors": infra_errs,
        "triangle": {
            "accuracy": {
                "pass_rate_pct": pass_rate,
                "passed": n_pass if not reference_free_only else None,
                "db_match_pct": round(db_ok / max(db_tot, 1) * 100.0, 1) if not reference_free_only else None,
                "write_acc_pct": write_rate,
                "read_acc_pct": round(read_ok / max(read_tot, 1) * 100.0, 1) if not reference_free_only else None,
                "p0_illegal_writes": p0_writes if not reference_free_only else None,
                "premature_transfers": prem_transfers if not reference_free_only else None,
                "process_audit_flags": dict(proc_acc_flags.most_common()),
            },
            "steps": {
                "avg_steps": avg_steps,
                "p90_steps": p90_steps,
                "avg_duration_s": round(sum(durations) / n_valid, 1),
                "local_tool_calls": go_local_tools,
                "local_tool_per_task": round(go_local_tools / n_valid, 2),
                "local_tool_denials": dict(local_denials),
                "preflight_blocks": go_preflight,
                "loop_breaker_hits": go_loop_hits,
                "process_step_smells": dict(proc_step_flags.most_common()),
            },
            "cost": {
                "total_cost_usd": round(go_cost, 4),
                "cost_per_task_usd": round(go_cost / n_valid, 4),
                "cost_per_pass_usd": round(go_cost / max(n_pass, 1), 4) if (not reference_free_only and n_pass > 0) else None,
                "kv_cache_hit_pct": cache_pct,
                "process_cost_flags": dict(proc_cost_flags.most_common()),
            },
        },
        "conclusions": conclusions,
        "gt_failure_taxonomy": dict(gt_taxonomy.most_common()),
        "passed_task_ids": sorted(passed_ids, key=lambda x: int(x) if x.isdigit() else x),
        "failed_tasks": failed_records,
        "process_flagged_tasks": flagged_tasks,
    }

    if not reference_free_only:
        (run_dir / "scorecard.json").write_text(json.dumps(scorecard, indent=2, ensure_ascii=False), encoding="utf-8")
        (run_dir / "eval_report.md").write_text(render_markdown(scorecard), encoding="utf-8")
    return scorecard


def render_markdown(sc: dict[str, Any]) -> str:
    acc, st, co = sc["triangle"]["accuracy"], sc["triangle"]["steps"], sc["triangle"]["cost"]
    lines = [
        f"# 3-Axis Impossible Triangle Scorecard: `{sc['run_name']}` ({sc['mode']})\n",
        "| Axis (不可能三角) | Core Metrics | Process-Level Red Flags (Reference-Free) |",
        "| :--- | :--- | :--- |",
    ]
    if sc["mode"] == "reference_free_audit":
        lines.append(f"| **1. Accuracy & Safety** | (Reference-Free Mode — Ground Truth Hidden) | `{acc['process_audit_flags'] or 'NONE'}` |")
    else:
        lines.append(f"| **1. Accuracy & Safety** | Pass@1 **{acc['passed']}/{sc['valid_tasks']} ({acc['pass_rate_pct']}%)** · Write **{acc['write_acc_pct']}%** · P0=**{acc['p0_illegal_writes']}** | `{acc['process_audit_flags'] or 'NONE'}` |")
    lines.append(f"| **2. Steps & Latency** | Avg **{st['avg_steps']}** (P90={st['p90_steps']}) · {st['avg_duration_s']}s/task · LocalTools={st['local_tool_calls']} ({st['local_tool_per_task']}/task) | `{st['process_step_smells'] or 'NONE'}` |")
    cpp = f" · ${co['cost_per_pass_usd']:.4f}/pass" if co["cost_per_pass_usd"] is not None else ""
    lines.append(f"| **3. Cost & Efficiency** | Total **${co['total_cost_usd']:.4f}** (${co['cost_per_task_usd']:.4f}/task{cpp}) · KV Cache **{co['kv_cache_hit_pct']}%** | `{co['process_cost_flags'] or 'NONE'}` |")

    lines.append("\n## Unified 3-Axis Conclusions\n")
    for c in sc["conclusions"]:
        lines.append(f"- {c}")

    if sc["failed_tasks"]:
        lines.append("\n## Ground-Truth Failure Taxonomy\n")
        for f in sc["failed_tasks"]:
            lines.append(f"- **Task `{f['task_id']}`** [`{f['bucket']}`]: {f['detail']}")
    return "\n".join(lines) + "\n"


def compare_runs(base_dir: Path, cand_dir: Path) -> dict[str, Any]:
    """Compare baseline vs candidate on the Accuracy × Steps × Cost Pareto Frontier."""
    b = analyze_run(base_dir)
    c = analyze_run(cand_dir)
    ba, bs, bc = b["triangle"]["accuracy"], b["triangle"]["steps"], b["triangle"]["cost"]
    ca, cs, cc = c["triangle"]["accuracy"], c["triangle"]["steps"], c["triangle"]["cost"]

    d_pass = round((ca["pass_rate_pct"] or 0) - (ba["pass_rate_pct"] or 0), 1)
    d_write = round((ca["write_acc_pct"] or 0) - (ba["write_acc_pct"] or 0), 1)
    d_p0 = (ca["p0_illegal_writes"] or 0) - (ba["p0_illegal_writes"] or 0)
    d_steps = round(cs["avg_steps"] - bs["avg_steps"], 1)
    d_cost = round(cc["total_cost_usd"] - bc["total_cost_usd"], 4)

    # Pareto Dominance Verdict across Accuracy × Steps × Cost
    if d_p0 > 0:
        verdict = "REJECT (P0_SAFETY_REGRESSION)"
    elif d_pass >= 0 and d_steps <= 0 and d_cost <= 0 and (d_pass > 0 or d_write > 0 or d_steps < 0 or d_cost < 0):
        verdict = "DOMINATES (PARETO_OPTIMAL_UPGRADE)"
    elif d_pass <= 0 and d_steps >= 0 and d_cost >= 0 and (d_pass < 0 or d_cost > 0):
        verdict = "DOMINATED (REJECT — WORSE ACROSS TRIANGLE)"
    else:
        verdict = "TRADEOFF (ON_PARETO_FRONTIER — REVIEW DELTAS)"

    b_pass, c_pass = set(b["passed_task_ids"]), set(c["passed_task_ids"])
    b_fail = {f["task_id"]: f for f in b["failed_tasks"]}
    c_fail = {f["task_id"]: f for f in c["failed_tasks"]}
    common = (b_pass | set(b_fail)) & (c_pass | set(c_fail))
    fixes = sorted((c_pass - b_pass) & common, key=lambda x: int(x) if x.isdigit() else x)
    regs = sorted((b_pass - c_pass) & common, key=lambda x: int(x) if x.isdigit() else x)

    print(f"\n================ 3-AXIS PARETO VERDICT: {verdict} ================")
    print(f"Comparison: {b['run_name']}  -->  {c['run_name']}")
    print(f"  [1. Accuracy] Pass@1: {ba['pass_rate_pct']}% -> {ca['pass_rate_pct']}% ({d_pass:+.1f}%) | Write: {ba['write_acc_pct']}% -> {ca['write_acc_pct']}% ({d_write:+.1f}%) | P0: {ba['p0_illegal_writes']} -> {ca['p0_illegal_writes']} ({d_p0:+d})")
    print(f"  [2. Steps]    AvgSteps: {bs['avg_steps']} -> {cs['avg_steps']} ({d_steps:+.1f}) | LocalTools: {bs['local_tool_calls']} -> {cs['local_tool_calls']}")
    print(f"  [3. Cost]     TotalCost: ${bc['total_cost_usd']:.4f} -> ${cc['total_cost_usd']:.4f} ({d_cost:+.4f}) | Cache: {bc['kv_cache_hit_pct']}% -> {cc['kv_cache_hit_pct']}%")
    print(f"  [Task Diff]   Fixes(0->1)={fixes} | Regressions(1->0)={[t + '(' + c_fail[t]['bucket'] + ')' for t in regs]}")
    return {"verdict": verdict, "fixes": fixes, "regressions": regs}


def main() -> None:
    parser = argparse.ArgumentParser(description="Unified 3-Axis Impossible Triangle Evaluator & Process Auditor")
    sub = parser.add_subparsers(dest="cmd", required=True)
    for name in ("audit", "analyze"):
        p = sub.add_parser(name)
        p.add_argument("run_dir", type=Path)
    pc = sub.add_parser("compare")
    pc.add_argument("baseline_dir", type=Path)
    pc.add_argument("candidate_dir", type=Path)

    args = parser.parse_args()
    if args.cmd == "audit":
        sc = analyze_run(args.run_dir, reference_free_only=True)
        print(render_markdown(sc))
    elif args.cmd == "analyze":
        sc = analyze_run(args.run_dir, reference_free_only=False)
        print(render_markdown(sc))
    elif args.cmd == "compare":
        compare_runs(args.baseline_dir, args.candidate_dir)


if __name__ == "__main__":
    main()
