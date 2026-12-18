"""Harbor Agent Adapter for go-agent-harness.

Usage with Harbor (after `make build-linux-amd64` or `make build-linux-arm64`):
    export OPENAI_BASE_URL="https://api.deepseek.com/v1"
    export OPENAI_API_KEY="sk-..."
    export HARNESS_BINARY_PATH="/path/to/go-agent-harness/bin/go-harness-linux-amd64"
    export HARNESS_PRESET="exp3_full"   # exp0_baseline | exp1_compaction | exp2_guardrails | exp3_full

    harbor run \\
      --dataset terminal-bench@2.0 \\
      --agent-import-path harbor_adapter.go_harness_agent:GoHarnessAgent \\
      --model deepseek-chat \\
      --n-concurrent 4
"""

from __future__ import annotations

import json
import os
import shlex
from pathlib import Path
from typing import Any

try:
    from harbor.agents.base import BaseAgent
    from harbor.environments.base import BaseEnvironment
    from harbor.models.agent.context import AgentContext
except ImportError:  # Allow importing/syntax-checking without harbor installed locally
    BaseAgent = object  # type: ignore[misc, assignment]
    BaseEnvironment = Any  # type: ignore[misc, assignment]
    AgentContext = Any  # type: ignore[misc, assignment]


PRESET_FLAGS: dict[str, list[str]] = {
    "exp0_baseline": [],
    "exp1_compaction": ["--enable-compaction"],
    "exp2_guardrails": ["--enable-compaction", "--enable-guardrails"],
    "exp3_full": ["--enable-compaction", "--enable-guardrails", "--enable-verify-gate"],
}


class GoHarnessAgent(BaseAgent):
    """Uploads the static Go harness binary into the Harbor container and runs it."""

    def __init__(
        self,
        logs_dir: Path,
        model_name: str | None = None,
        preset: str | None = None,
        binary_path: str | None = None,
        max_steps: int = 25,
        *args: Any,
        **kwargs: Any,
    ) -> None:
        if BaseAgent is not object:
            super().__init__(logs_dir=logs_dir, model_name=model_name, *args, **kwargs)
        else:
            self.logs_dir = logs_dir
            self.model_name = model_name
        self.preset = preset or os.environ.get("HARNESS_PRESET", "exp3_full")
        if self.preset not in PRESET_FLAGS:
            raise ValueError(f"Unknown HARNESS_PRESET={self.preset!r}; expected one of {list(PRESET_FLAGS)}")
        self.binary_path = Path(
            binary_path
            or os.environ.get(
                "HARNESS_BINARY_PATH",
                str(Path(__file__).resolve().parent.parent / "bin" / "go-harness-linux-amd64"),
            )
        )
        self.max_steps = int(os.environ.get("HARNESS_MAX_STEPS", str(max_steps)))

    @staticmethod
    def name() -> str:
        return "go-agent-harness"

    def version(self) -> str | None:
        return f"0.1.0-{self.preset}"

    async def setup(self, environment: BaseEnvironment) -> None:
        bin_path = self.binary_path
        if not os.environ.get("HARNESS_BINARY_PATH"):
            # Auto-detect container arch so both amd64 and arm64 Docker images work seamlessly.
            res = await environment.exec("uname -m")
            arch = (res.stdout or "").strip()
            bin_dir = Path(__file__).resolve().parent.parent / "bin"
            if arch in ("aarch64", "arm64"):
                candidate = bin_dir / "go-harness-linux-arm64"
            else:
                candidate = bin_dir / "go-harness-linux-amd64"
            if candidate.exists():
                bin_path = candidate

        if not bin_path.exists():
            raise FileNotFoundError(
                f"Go harness Linux binary not found at {bin_path}. "
                "Run `make build-linux-amd64 build-linux-arm64` first."
            )
        await environment.upload_file(bin_path, "/usr/local/bin/go-harness")
        await environment.exec("chmod +x /usr/local/bin/go-harness && mkdir -p /logs/agent")

    async def run(
        self,
        instruction: str,
        environment: BaseEnvironment,
        context: AgentContext,
    ) -> None:
        model = (self.model_name or os.environ.get("HARNESS_MODEL") or "deepseek-chat").split("/")[-1]
        base_url = os.environ.get("OPENAI_BASE_URL", "https://api.deepseek.com/v1")
        api_key = os.environ.get("OPENAI_API_KEY", "")
        if not api_key:
            raise RuntimeError("OPENAI_API_KEY must be set in host environment")

        timeout = os.environ.get("HARNESS_TIMEOUT", "4m")
        flags = [
            "/usr/local/bin/go-harness",
            "--model", model,
            "--base-url", base_url,
            "--max-steps", str(self.max_steps),
            "--timeout", timeout,
            "--trace-out", "/logs/agent/trace.jsonl",
            *PRESET_FLAGS[self.preset],
        ]
        cmd = " ".join(shlex.quote(x) for x in flags) + " > /logs/agent/summary.json 2> /logs/agent/stderr.log"

        env_vars = {
            "OPENAI_API_KEY": api_key,
            "HARNESS_TASK": instruction,
            # Avoid Go runtime multi-OS-thread atomic CAS bugs under qemu-x86_64 emulation on Apple Silicon.
            "GOMAXPROCS": os.environ.get("HARNESS_GOMAXPROCS", "1"),
        }
        if os.environ.get("HARNESS_TLS_INSECURE"):
            env_vars["HARNESS_TLS_INSECURE"] = os.environ["HARNESS_TLS_INSECURE"]
        if os.environ.get("HARNESS_COMPACTION_MODE"):
            env_vars["HARNESS_COMPACTION_MODE"] = os.environ["HARNESS_COMPACTION_MODE"]
        if os.environ.get("HARNESS_STOP_MODE"):
            env_vars["HARNESS_STOP_MODE"] = os.environ["HARNESS_STOP_MODE"]
        if os.environ.get("HARNESS_MODEL_MODE"):
            env_vars["HARNESS_MODEL_MODE"] = os.environ["HARNESS_MODEL_MODE"]
        if os.environ.get("HARNESS_REASON_MODEL"):
            env_vars["HARNESS_REASON_MODEL"] = os.environ["HARNESS_REASON_MODEL"]
        if os.environ.get("HARNESS_MODEL_OVERRIDE_FILE"):
            env_vars["HARNESS_MODEL_OVERRIDE_FILE"] = os.environ["HARNESS_MODEL_OVERRIDE_FILE"]
        if os.environ.get("HARNESS_ENABLE_SUBAGENTS"):
            env_vars["HARNESS_ENABLE_SUBAGENTS"] = os.environ["HARNESS_ENABLE_SUBAGENTS"]

        await environment.exec(
            command=cmd,
            env=env_vars,
        )

        # Pull summary.json + trace.jsonl back into Harbor's host logs_dir if present
        summary_host = self.logs_dir / "summary.json"
        trace_host = self.logs_dir / "trace.jsonl"
        try:
            await environment.download_file("/logs/agent/summary.json", summary_host)
            await environment.download_file("/logs/agent/trace.jsonl", trace_host)
        except Exception:
            pass

        if summary_host.exists():
            try:
                data = json.loads(summary_host.read_text(encoding="utf-8"))
                context.n_input_tokens = data.get("prompt_tokens", 0)
                context.n_output_tokens = data.get("completion_tokens", 0)
                context.n_cache_tokens = data.get("cache_hit_tokens", 0)
                context.cost_usd = data.get("estimated_cost_usd", 0.0)
                context.metadata = {
                    "preset": self.preset,
                    "steps": data.get("steps", 0),
                    "stop_reason": data.get("stop_reason", ""),
                    "cache_hit_rate": data.get("cache_hit_rate", 0.0),
                    "truncated_turns": data.get("truncated_turns", 0),
                    "loop_breaker_hits": data.get("loop_breaker_hits", 0),
                    "verify_gate_rejects": data.get("verify_gate_rejects", 0),
                    "duration_ms": data.get("duration_ms", 0),
                }
            except json.JSONDecodeError:
                pass
