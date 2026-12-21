"""Run head-to-head tau2-bench evaluations comparing official `llm_agent` vs `go_harness`.

Usage:
    DEEPSEEK_API_KEY="sk-..." /path/to/tau2-bench/.venv/bin/python \
        tau2_adapter/run_tau2_eval.py --domain retail --num-tasks 5 --agent go_harness
"""

from __future__ import annotations

import argparse
import os
import sys
from pathlib import Path

# Ensure tau2_adapter is importable
sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

import tau2.config as tau2_config
import tau2.evaluator.evaluator_nl_assertions as nl_eval
from tau2.data_model.simulation import TextRunConfig
from tau2.registry import registry
from tau2.run import run_domain

from tau2_adapter.go_harness_tau_agent import create_go_harness_tau_agent


def main() -> None:
    parser = argparse.ArgumentParser(description="Evaluate go-agent-harness on Sierra tau2-bench")
    parser.add_argument("--domain", default="retail", choices=["retail", "airline", "telecom"])
    parser.add_argument("--agent", default="go_harness", choices=["go_harness", "llm_agent"])
    parser.add_argument("--agent-llm", default="deepseek/deepseek-chat")
    parser.add_argument("--user-llm", default="deepseek/deepseek-chat")
    parser.add_argument("--num-tasks", type=int, default=5)
    parser.add_argument("--num-trials", type=int, default=1)
    parser.add_argument("--max-concurrency", type=int, default=3)
    parser.add_argument("--save-to", default=None)
    args = parser.parse_args()

    # Route tau2's NL-assertion judge through DeepSeek too so no OpenAI key is needed.
    tau2_config.DEFAULT_LLM_NL_ASSERTIONS = args.user_llm
    if hasattr(nl_eval, "DEFAULT_LLM_NL_ASSERTIONS"):
        nl_eval.DEFAULT_LLM_NL_ASSERTIONS = args.user_llm

    if "go_harness" not in registry.get_agents():
        registry.register_agent_factory(create_go_harness_tau_agent, name="go_harness")

    save_name = args.save_to or f"tau2_{args.domain}_{args.agent}_{args.num_tasks}"
    cfg = TextRunConfig(
        domain=args.domain,
        agent=args.agent,
        llm_agent=args.agent_llm,
        llm_user=args.user_llm,
        num_tasks=args.num_tasks,
        num_trials=args.num_trials,
        max_concurrency=args.max_concurrency,
        save_to=save_name,
    )
    results = run_domain(cfg)

    passed = sum(1 for s in results.simulations if s.reward_info and s.reward_info.reward >= 1.0)
    total = len(results.simulations)
    avg_reward = sum((s.reward_info.reward if s.reward_info else 0.0) for s in results.simulations) / max(total, 1)
    total_agent_cost = sum(s.agent_cost or 0.0 for s in results.simulations)
    print(f"\n=== SUMMARY ({args.domain} | {args.agent}) ===")
    print(f"Pass@1: {passed}/{total} ({passed/max(total,1)*100:.1f}%) | Avg Reward: {avg_reward:.4f} | Agent Cost: ${total_agent_cost:.4f}")
    for s in results.simulations:
        rew = s.reward_info.reward if s.reward_info else 0.0
        db = s.reward_info.db_check.db_match if (s.reward_info and s.reward_info.db_check) else None
        print(f"  task={s.task_id:4s} reward={rew:.2f} db_match={str(db):5s} term={s.termination_reason} dur={s.duration:.1f}s cost=${(s.agent_cost or 0.0):.4f}")


if __name__ == "__main__":
    main()
