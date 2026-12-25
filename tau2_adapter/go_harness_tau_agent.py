"""tau2-bench HalfDuplexAgent adapter backed by go-agent-harness (--serve-stdio).

Architecture:
  tau2-bench owns the domain database, business API tool execution, user simulator,
  and deterministic DB-state verifier.
  go-agent-harness owns the LLM client, dynamic model routing/hot-swap, strict prompt
  isolation, compaction, loop-breaking guardrails, and exact per-model USD cost accounting.
"""

from __future__ import annotations

import itertools
import json
import os
import subprocess
import threading
from pathlib import Path
from typing import Any, List, Optional

from pydantic import BaseModel, ConfigDict

from tau2.agent.base_agent import HalfDuplexAgent, ValidAgentInputMessage
from tau2.data_model.message import (
    AssistantMessage,
    Message,
    MultiToolMessage,
    ToolCall,
    ToolMessage,
    UserMessage,
)
from tau2.environment.tool import Tool


_SIM_COUNTER = itertools.count(1)
_COUNTER_LOCK = threading.Lock()


class GoHarnessTauState(BaseModel):
    """Holds the live go-harness --serve-stdio subprocess for one simulation."""

    model_config = ConfigDict(arbitrary_types_allowed=True)

    proc: Any = None
    sim_id: int = 0
    trace_path: Optional[str] = None
    total_cost_usd: float = 0.0
    total_prompt_tokens: int = 0
    total_completion_tokens: int = 0
    total_cache_hit_tokens: int = 0
    turns: int = 0


class GoHarnessTauAgent(HalfDuplexAgent[GoHarnessTauState]):
    """tau2-bench HalfDuplexAgent delegating every decision to `go-harness --serve-stdio`."""

    def __init__(
        self,
        tools: List[Tool],
        domain_policy: str,
        binary_path: Optional[str] = None,
        model: str = "deepseek-chat",
        reason_model: str = "deepseek-reasoner",
        model_mode: str = "auto",
        enable_guardrails: bool = True,
        enable_compaction: bool = True,
        enable_skills: bool = False,
        skill_mode: str = "",
        skills_dir: Optional[str] = None,
        trace_dir: Optional[str] = None,
        additional_stop_tool_names: frozenset[str] = frozenset(),
    ):
        super().__init__(tools=tools, domain_policy=domain_policy)
        default_bin = Path(__file__).resolve().parent.parent / "bin" / "go-harness"
        self.binary_path = str(binary_path or os.environ.get("HARNESS_BINARY_PATH") or default_bin)
        self.model = model
        self.reason_model = reason_model
        self.model_mode = model_mode
        self.enable_guardrails = enable_guardrails
        self.enable_compaction = enable_compaction
        self.enable_skills = enable_skills
        self.skill_mode = skill_mode or os.environ.get("HARNESS_SKILL_MODE", "")
        self.skills_dir = skills_dir or os.environ.get("HARNESS_SKILLS_DIR") or None
        self.trace_dir = trace_dir or os.environ.get("HARNESS_TRACE_DIR") or None
        self.additional_stop_tool_names = additional_stop_tool_names

    def is_stop(self, message: AssistantMessage) -> bool:
        return any(
            call.name in self.additional_stop_tool_names
            for call in (message.tool_calls or [])
        )

    def _spawn_process(self, trace_path: Optional[str] = None) -> subprocess.Popen[str]:
        cmd = [
            self.binary_path,
            "--serve-stdio",
            "--model", self.model,
            "--reason-model", self.reason_model,
            "--model-mode", self.model_mode,
            "--timeout", "10m",
        ]
        if trace_path:
            cmd.extend(["--trace-out", trace_path])
        if self.enable_guardrails:
            cmd.append("--enable-guardrails")
        if self.enable_compaction:
            cmd.append("--enable-compaction")
        if self.enable_skills:
            cmd.append("--enable-skills")
        if self.skill_mode:
            cmd.extend(["--skill-mode", self.skill_mode])
        if self.skills_dir:
            cmd.extend(["--skills-dir", self.skills_dir])

        env = os.environ.copy()
        if not env.get("OPENAI_API_KEY") and env.get("DEEPSEEK_API_KEY"):
            env["OPENAI_API_KEY"] = env["DEEPSEEK_API_KEY"]
        env.setdefault("OPENAI_BASE_URL", "https://api.deepseek.com/v1")

        return subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
            env=env,
        )

    def _rpc(self, proc: subprocess.Popen[str], payload: dict[str, Any]) -> dict[str, Any]:
        assert proc.stdin is not None and proc.stdout is not None
        proc.stdin.write(json.dumps(payload, ensure_ascii=False) + "\n")
        proc.stdin.flush()
        line = proc.stdout.readline()
        if not line:
            stderr = proc.stderr.read() if proc.stderr else ""
            raise RuntimeError(f"go-harness --serve-stdio exited unexpectedly: {stderr}")
        resp = json.loads(line)
        if resp.get("type") == "error":
            raise RuntimeError(f"go-harness error: {resp.get('error')}")
        return resp

    def get_init_state(
        self, message_history: Optional[list[Message]] = None
    ) -> GoHarnessTauState:
        with _COUNTER_LOCK:
            sim_id = next(_SIM_COUNTER)
        trace_path: Optional[str] = None
        if self.trace_dir:
            Path(self.trace_dir).mkdir(parents=True, exist_ok=True)
            trace_path = str(Path(self.trace_dir) / f"sim_{sim_id:03d}.trace.jsonl")
        proc = self._spawn_process(trace_path=trace_path)
        tool_defs = [t.openai_schema for t in self.tools]
        self._rpc(
            proc,
            {
                "type": "init",
                "domain_policy": self.domain_policy,
                "tools": tool_defs,
            },
        )
        return GoHarnessTauState(proc=proc, sim_id=sim_id, trace_path=trace_path)

    def generate_next_message(
        self, message: ValidAgentInputMessage, state: GoHarnessTauState
    ) -> tuple[AssistantMessage, GoHarnessTauState]:
        incoming: list[dict[str, Any]] = []
        if isinstance(message, MultiToolMessage):
            for tm in message.tool_messages:
                incoming.append(
                    {
                        "role": "tool",
                        "tool_call_id": tm.id,
                        "name": getattr(tm, "name", "") or "",
                        "content": tm.content or "",
                    }
                )
        elif isinstance(message, ToolMessage):
            incoming.append(
                {
                    "role": "tool",
                    "tool_call_id": message.id,
                    "name": getattr(message, "name", "") or "",
                    "content": message.content or "",
                }
            )
        elif isinstance(message, UserMessage):
            incoming.append({"role": "user", "content": message.content or ""})
        else:
            raise ValueError(f"Unsupported input message type: {type(message)}")

        resp = self._rpc(state.proc, {"type": "step", "messages": incoming})
        state.turns += 1
        state.total_cost_usd += float(resp.get("cost_usd", 0.0))
        state.total_prompt_tokens += int(resp.get("prompt_tokens", 0))
        state.total_completion_tokens += int(resp.get("completion_tokens", 0))
        state.total_cache_hit_tokens += int(resp.get("cache_hit_tokens", 0))

        raw_tcs = resp.get("tool_calls") or []
        tau_tcs: Optional[list[ToolCall]] = None
        if raw_tcs:
            tau_tcs = []
            for tc in raw_tcs:
                fn = tc.get("function", {})
                raw_args = fn.get("arguments", "{}")
                try:
                    parsed_args = json.loads(raw_args) if isinstance(raw_args, str) else dict(raw_args)
                except json.JSONDecodeError:
                    parsed_args = {}
                tau_tcs.append(
                    ToolCall(
                        id=tc.get("id", ""),
                        name=fn.get("name", ""),
                        arguments=parsed_args,
                        requestor="assistant",
                    )
                )

        content = resp.get("content") or None
        if tau_tcs:
            content = None

        assistant_msg = AssistantMessage(
            role="assistant",
            content=content,
            tool_calls=tau_tcs,
            cost=float(resp.get("cost_usd", 0.0)),
            usage={
                "prompt_tokens": int(resp.get("prompt_tokens", 0)),
                "completion_tokens": int(resp.get("completion_tokens", 0)),
            },
        )
        return assistant_msg, state

    def stop(
        self,
        message: Optional[ValidAgentInputMessage] = None,
        state: Optional[GoHarnessTauState] = None,
    ) -> None:
        if state is None or state.proc is None:
            return
        try:
            closed = self._rpc(state.proc, {"type": "close"})
            if state.trace_path and isinstance(closed.get("summary"), dict):
                sum_path = state.trace_path.replace(".trace.jsonl", ".summary.json")
                Path(sum_path).write_text(
                    json.dumps(closed["summary"], indent=2, ensure_ascii=False),
                    encoding="utf-8",
                )
        except Exception:
            pass
        try:
            state.proc.terminate()
            state.proc.wait(timeout=3)
        except Exception:
            try:
                state.proc.kill()
            except Exception:
                pass
        state.proc = None


def create_go_harness_tau_agent(
    tools: List[Tool],
    domain_policy: str,
    llm: Optional[str] = None,
    llm_args: Optional[dict] = None,
    **kwargs: Any,
) -> GoHarnessTauAgent:
    """Factory function compatible with tau2.registry.register_agent_factory."""
    model = (llm or os.environ.get("HARNESS_MODEL") or "deepseek-chat").split("/")[-1]
    return GoHarnessTauAgent(
        tools=tools,
        domain_policy=domain_policy,
        model=model,
        reason_model=os.environ.get("HARNESS_REASON_MODEL", "deepseek-reasoner"),
        model_mode=os.environ.get("HARNESS_MODEL_MODE", "fixed"),
        enable_guardrails=os.environ.get("HARNESS_ENABLE_GUARDRAILS", "1") == "1",
        enable_compaction=os.environ.get("HARNESS_ENABLE_COMPACTION", "1") == "1",
        enable_skills=os.environ.get("HARNESS_ENABLE_SKILLS", "0") == "1",
        skill_mode=os.environ.get("HARNESS_SKILL_MODE", ""),
        additional_stop_tool_names=kwargs.get("additional_stop_tool_names", frozenset()),
    )
