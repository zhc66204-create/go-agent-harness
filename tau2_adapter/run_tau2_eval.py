"""Run tau2-bench evaluations with full execution trace & failure-report collection.

Supports strict zero-leakage `--task-split test` ablation comparing Bare Harness
(`--enable-skills=false`) vs Dedicated Customer-Service Harness (`--enable-skills=true`).
"""

from __future__ import annotations

import argparse
import json
import os
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
TAU2_ROOT = REPO_ROOT.parent / "tau2-bench"
sys.path.insert(0, str(REPO_ROOT))


def _patch_tau2_judges(judge_llm: str) -> None:
    """Route ALL tau2 internal judges (NL assertions, auth classifier, semantic communicate
    judges from production_judges.json) through DeepSeek so there are 0 OpenAI 401 Infra Errors."""
    import litellm
    import tau2.config as tau2_config

    tau2_config.DEFAULT_LLM_NL_ASSERTIONS = judge_llm
    tau2_config.DEFAULT_LLM_NL_ASSERTIONS_ARGS = {"temperature": 0.0}
    tau2_config.DEFAULT_LLM_EVAL_USER_SIMULATOR = judge_llm
    tau2_config.DEFAULT_LLM_ENV_INTERFACE = judge_llm
    if hasattr(tau2_config, "DEFAULT_SEMANTIC_COMMUNICATE_MODEL"):
        tau2_config.DEFAULT_SEMANTIC_COMMUNICATE_MODEL = judge_llm
    if hasattr(tau2_config, "DEFAULT_SEMANTIC_COMMUNICATE_MODEL_ARGS"):
        tau2_config.DEFAULT_SEMANTIC_COMMUNICATE_MODEL_ARGS = {"temperature": 0.0}

    # Wrap litellm.completion directly (used by EVERY tau2 evaluator/judge regardless of import order)
    # so any hardcoded gpt-* / openai/gpt-* judge call transparently routes to DeepSeek.
    orig_completion = litellm.completion

    def _patched_completion(*args, **kwargs):
        model = kwargs.get("model") or (args[0] if args else "")
        if isinstance(model, str) and (model.startswith("gpt-") or model.startswith("openai/gpt-")):
            if "model" in kwargs:
                kwargs["model"] = judge_llm
            else:
                args = (judge_llm,) + args[1:]
            kwargs.pop("reasoning_effort", None)
        return orig_completion(*args, **kwargs)

    litellm.completion = _patched_completion


def _write_failure_report(results: object, out_dir: Path, domain: str, agent: str) -> None:
    """Write a readable Markdown report of every failed simulation with full turn-by-turn traces."""
    sims = getattr(results, "simulations", [])
    lines = [f"# tau2-bench Failure Traces ({domain} | {agent})\n"]
    failed = [s for s in sims if not (s.reward_info and s.reward_info.reward >= 1.0)]
    lines.append(f"Total: {len(sims)} | Passed: {len(sims) - len(failed)} | Failed: {len(failed)}\n")

    for s in failed:
        rew = s.reward_info.reward if s.reward_info else 0.0
        db = s.reward_info.db_check.db_match if (s.reward_info and s.reward_info.db_check) else None
        lines.append(f"\n---\n## Task `{s.task_id}` (reward={rew:.2f}, db_match={db}, term={s.termination_reason}, dur={s.duration:.1f}s)\n")

        if s.reward_info and s.reward_info.action_checks:
            lines.append("### Action Checks")
            for ac in s.reward_info.action_checks:
                mark = "✅" if ac.action_match else "❌"
                lines.append(f"- {mark} `{ac.action.name}({json.dumps(ac.action.arguments, ensure_ascii=False)})`")

        if s.reward_info and s.reward_info.nl_assertions:
            lines.append("### NL Assertions")
            for na in s.reward_info.nl_assertions:
                mark = "✅" if na.met else "❌"
                lines.append(f"- {mark} {na.nl_assertion} — *{na.justification}*")

        lines.append("### Full Trajectory")
        for idx, m in enumerate(s.messages or []):
            role = getattr(m, "role", "?")
            content = (getattr(m, "content", None) or "").strip()
            tcs = getattr(m, "tool_calls", None) or []
            if tcs:
                tc_str = "; ".join(f"{tc.name}({json.dumps(tc.arguments, ensure_ascii=False)})" for tc in tcs)
                lines.append(f"{idx+1}. **{role}** [TOOL_CALL]: `{tc_str}`")
            elif role == "tool":
                short = content[:400] + ("..." if len(content) > 400 else "")
                lines.append(f"{idx+1}. **tool** (`{getattr(m, 'id', '')}`): `{short}`")
            else:
                lines.append(f"{idx+1}. **{role}**: {content}")

    (out_dir / "failed_traces.md").write_text("\n".join(lines) + "\n", encoding="utf-8")


def main() -> None:
    parser = argparse.ArgumentParser(description="Evaluate go-agent-harness on Sierra tau2-bench")
    parser.add_argument("--domain", default="airline", choices=["retail", "airline", "telecom", "banking_knowledge"])
    parser.add_argument("--agent", default="go_harness", choices=["go_harness", "llm_agent"])
    parser.add_argument("--agent-llm", default="deepseek/deepseek-chat")
    parser.add_argument("--user-llm", default="deepseek/deepseek-chat")
    parser.add_argument("--task-split", default=None, choices=["train", "test", "base"])
    parser.add_argument("--task-ids", default=None, help="Optional comma-separated task IDs (e.g. '15,39')")
    parser.add_argument("--num-tasks", type=int, default=20)
    parser.add_argument("--num-trials", type=int, default=1)
    parser.add_argument("--max-concurrency", type=int, default=5)
    parser.add_argument("--enable-skills", action="store_true", help="Enable legacy domain skills + deterministic local tools + pre-write gate")
    parser.add_argument("--skill-mode", default="", choices=["", "none", "hooks", "domain"], help="Skill loading mode: none | hooks (event-driven domain-agnostic) | domain")
    parser.add_argument("--model-mode", default="fixed", choices=["fixed", "auto", "always-reason"])
    parser.add_argument("--save-to", default=None)
    args = parser.parse_args()

    _patch_tau2_judges(args.user_llm)

    from tau2.data_model.simulation import TextRunConfig
    from tau2.registry import registry
    from tau2.run import run_domain
    from tau2_adapter.go_harness_tau_agent import create_go_harness_tau_agent

    if "go_harness" not in registry.get_agents():
        registry.register_agent_factory(create_go_harness_tau_agent, name="go_harness")

    effective_skill_mode = args.skill_mode or ("domain" if args.enable_skills else "none")
    os.environ["HARNESS_ENABLE_SKILLS"] = "1" if effective_skill_mode == "domain" else "0"
    os.environ["HARNESS_SKILL_MODE"] = effective_skill_mode
    os.environ["HARNESS_MODEL_MODE"] = args.model_mode

    mode_tag = {"none": "bare", "hooks": "skill_hooks", "domain": "cs_skills"}[effective_skill_mode]
    split_tag = args.task_split or "all"
    save_name = args.save_to or f"tau2_{args.domain}_{split_tag}_{mode_tag}_{args.num_tasks}"
    out_dir = REPO_ROOT / "results" / "tau2_runs" / save_name
    go_trace_dir = out_dir / "go_traces"
    go_trace_dir.mkdir(parents=True, exist_ok=True)
    os.environ["HARNESS_TRACE_DIR"] = str(go_trace_dir)

    task_ids = None
    if args.task_ids:
        task_ids = [t.strip() for t in args.task_ids.split(",") if t.strip()]
    elif args.task_split:
        split_file = TAU2_ROOT / "data" / "tau2" / "domains" / args.domain / "split_tasks.json"
        splits = json.loads(split_file.read_text(encoding="utf-8"))
        task_ids = splits[args.task_split][: args.num_tasks] if args.num_tasks else splits[args.task_split]

    cfg = TextRunConfig(
        domain=args.domain,
        agent=args.agent,
        llm_agent=args.agent_llm,
        llm_user=args.user_llm,
        task_ids=task_ids,
        num_tasks=None if task_ids else args.num_tasks,
        num_trials=args.num_trials,
        max_concurrency=args.max_concurrency,
        save_to=save_name,
    )
    results = run_domain(cfg)

    (out_dir / "simulations.json").write_text(results.model_dump_json(indent=2), encoding="utf-8")
    _write_failure_report(results, out_dir, args.domain, f"{args.agent}:{mode_tag}")

    # Generate standardized 6-dimension Scorecard + Automated Failure Taxonomy
    from tau2_adapter.evaluator import analyze_run, render_markdown

    sc = analyze_run(out_dir)
    print("\n" + render_markdown(sc))
    print(f"Traces & Scorecard saved to: {out_dir}")


if __name__ == "__main__":
    main()
