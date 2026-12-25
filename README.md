# go-agent-harness

English | [简体中文](README_CN.md)

[![HuggingFace Dataset](https://img.shields.io/badge/🤗%20Dataset-go--agent--harness--trajectories-yellow)](https://huggingface.co/datasets/haicha-aaa/go-agent-harness-trajectories)

A zero-dependency, production-oriented **Go Agent Runtime / Harness** built from scratch using only the Go standard library, engineered for controlled ablation studies and cross-domain benchmarking across **Terminal-Bench 2.0** (Linux/DevOps), **SWE-bench Verified** (large-repo bug fixing), and **Sierra τ-bench / `tau2-bench`** (enterprise Retail, Airline & Telecom SOP customer service).

---

## Key Highlights

- **Zero External Dependencies (`go.mod` = stdlib only)**: Cross-compiles to ~8MB static Linux binaries (`amd64` / `arm64`) that drop straight into any minimal Docker container with zero Python/tmux setup failures.
- **9-Tool Orthogonal ACI + Schema Contract Test**: Cleanly separated read-only vs mutating tools (`bash`, `finish`, `read_file`, `grep_files`, `glob_files`, `edit_file`, `write_file`, `task_manage`, `todo_write`), enforced by `TestToolSchemaContract` so every parameter always carries explicit `type` + `description`.
- **5-Layer Onion Execution Middleware**: Declaratively assembled per ablation preset (`ValidateArgs` → `LoopBreaker` → `WorkspaceMutation` → `OutputCompaction` → `Tool.Execute`).
- **Stateful Persistent Shell + Async Task Pool**:
  - Single long-lived `bash` process preserving `cd`, exported env vars, and virtualenvs via random-UUID sentinel framing, dual Idle/Hard timeouts, and `Setpgid` + `-pgid SIGKILL` orphan-free cleanup.
  - `bash(run_in_background=true)` + `task_manage(wait|logs|kill|list)` streaming output directly to `/tmp/harness_tasks/` to prevent OOM on long builds/servers.
- **Two-Stage KV-Cache-Friendly Context Compaction (`internal/compaction`)**:
  - **Stage 1 (`ObservationMasking` + Spill-on-Mask)**: Spills old tool observations to `/tmp/harness_spill/` before masking (32K token watermark / keep-10 recent turns), leaving a lossless disk pointer for on-demand `read_file`/`grep_files` retrieval, preserving **82%–95.5% KV Prompt Cache hit rate**.
  - **Stage 2 (`LLMSummary` → `RuleCheckpoint` fallback)**: Compacts atomic `(assistant + tool_calls)` turn groups at 64K token watermark into a 6-section high-fidelity checkpoint (inspired by Claude Code `/compact`) without ever splitting `tool_call_id` pairs, then automatically re-pins the active `todo_write` checklist.
- **Pluggable Termination Controller (`internal/termination`)**: Supports `--stop-mode=fixed|budget|adaptive` for controlled ablation — combining real USD cost / wall-clock ceilings, two-stage 70%/90% soft convergence ramps, and progress-based stagnation early-stopping (penalizing thrashing `+3` vs novel exploration `+1`).
- **Dynamic Model Router & Live Hot-Swapping (`internal/router`)**: Supports `--model-mode=auto|fixed|always-reason` — classifies task complexity at step 0 (`deepseek-chat` vs `deepseek-reasoner`), auto-escalates mid-trajectory on stagnation/loop-breaker hits with cross-model `reasoning_content` sanitization, and polls `--model-override-file` every step for live zero-restart hot-swapping with exact per-model USD cost accounting.
- **Concurrent Sub-Agent Fan-Out (`run_subagents`)**: Pure-Go `goroutine` + bounded semaphore execution of 1–6 isolated child Runners per turn (`readonly` exploration/review vs `worker` disjoint-file editing), heterogeneous per-subtask model selection (`fast` vs `reason`), hard recursion-depth guard, and thread-safe token/cost rollup into parent `RunSummary`.
- **Strict System/User Prompt Isolation**: Static trusted `system` prefix (preserving **90.6%–95.5% KV Cache hit rate**), untrusted repo `AGENTS.md`/`CLAUDE.md` isolated in `<project-instructions>`, dynamic harness nudges wrapped in `<system-reminder>`, and dedicated `subagent_readonly.md` / `subagent_worker.md` prompts.
- **External-Tool Conversational Mode (`--serve-stdio`) + Progressive-Disclosure Domain Skills (`internal/skills`) & Deterministic Service Tools (`internal/service`)**: Runs the same Go runtime over NDJSON stdin/stdout for multi-turn enterprise SOP environments (e.g. **Sierra `tau2-bench`** Retail & Airline), supporting `go:embed` + external `--skills-dir` hot-override skills, dynamic local tool binding (`policy_check_action`, `calc_service_math`, `service_checklist`), Session Entity Ledger, and Pre-Write Policy Gate.
- **3-Axis Impossible Triangle Evaluator & Reference-Free Process Auditor (`tau2_adapter/evaluator.py`)**: Evaluates and gates every Harness change across **Accuracy/Safety (P0 redlines) × Steps × Cost**, supporting both 100% reference-free production trajectory auditing (`audit`) and offline Pareto dominance gating (`compare`: `DOMINATES` | `TRADEOFF` | `REJECT`).
- **32/32 Race-Detector Unit Tests Passing** (`go test -v -race ./...`).

---

## Architecture

```mermaid
flowchart TD
    U[Task Instruction + AGENTS.md] --> L[Agent Loop<br/>internal/harness/loop.go]
    L --> P[go:embed Prompts<br/>Codex + Terminus-2 + Claude Code]
    L --> C[Two-Stage Compactor<br/>internal/compaction]
    C -->|Stage 1: Soft Watermark| M[ObservationMasking<br/>Spill-on-Mask Disk Cache]
    C -->|Stage 2: Hard Watermark| S[LLMSummary 6-Section Checkpoint<br/>Fallback: RuleCheckpoint + TODO Pin]
    L --> LLM[OpenAI-Compat LLM Client<br/>Retry + Cache Hit % + Cost USD]
    L -->|finish / assistant_stop| VG{Verify-Before-Finish Gate<br/>No unverified mutations?}
    VG -->|Reject| L
    VG -->|Pass| OUT[summary.json + trace.jsonl]
    L -->|tool_calls| MW1[1. ValidateArgs Middleware]
    MW1 --> MW2[2. LoopBreaker Middleware<br/>Error / Repeat / Timeout]
    MW2 --> MW3[3. WorkspaceMutation Middleware<br/>Dir Fingerprint Snapshot]
    MW3 --> MW4[4. OutputCompaction Middleware<br/>Head+Tail + Spill >4KB]
    MW4 --> REG[Tool Registry - 9 ACI Tools]
    REG --> SH[PersistentShell<br/>Setpgid + Idle/Hard Timeout]
    REG --> TM[TaskManager<br/>Async Stream-to-Disk Pool]
    REG --> FS[read/grep/glob/edit/write + todo_write]
```

---

## Repository Structure

```text
go-agent-harness/
├── cmd/harness/main.go                  # CLI entry, SIGTERM flush, budget fuses (--max-steps/--max-tokens/--max-cost)
├── internal/
│   ├── llm/client.go                    # OpenAI-compatible client, 3x backoff retry, cache-hit & USD cost estimation
│   ├── harness/
│   │   ├── loop.go                      # Core Agent Loop, Verify Gate, truncation guard, <system-reminder>, JSONL trace
│   │   ├── serve.go                     # External-Tool Conversational Mode (--serve-stdio NDJSON bridge for tau2-bench)
│   │   ├── subagent.go                  # Isolated child Runner executor, recursion guard, thread-safe telemetry rollup
│   │   ├── prompt.go                    # go:embed static system prompts + isolated <project-instructions> user builder
│   │   ├── prompts/                     # system_base.md, system_guardrails.md, system_subagents.md, system_conversational.md, subagent_*.md
│   │   ├── loop_test.go                 # 17 race unit tests (Schema contract, prompt isolation, shell, tasks, guards)
│   │   ├── serve_test.go                # NDJSON conversational bridge unit test
│   │   └── subagent_test.go             # Concurrent goroutine fan-out + heterogeneous model + race rollup test
│   ├── tools/
│   │   ├── tool.go                      # Tool interface, ToolCallContext, Handler/Middleware onion Chain, Registry
│   │   ├── middleware.go                # ValidateArgs, LoopBreaker, WorkspaceMutation, OutputCompaction (16KB)
│   │   ├── builtin.go                   # bash, finish, read_file, grep_files, glob_files, edit_file, write_file
│   │   ├── subagent.go                  # run_subagents concurrent fan-out tool (goroutine + bounded semaphore)
│   │   ├── shell_session.go             # Persistent interactive bash (sentinel framing + dual timeout + SIGINT/SIGKILL)
│   │   ├── task_manager.go              # Async background task pool + task_manage tool
│   │   └── todo.go                      # In-memory TodoStore + todo_write tool (survives compaction)
│   ├── compaction/
│   │   ├── compactor.go                 # Compactor interface, atomic Turn grouping, HybridCompactor (32K/64K watermarks)
│   │   ├── masking.go                   # ObservationMasking with Spill-on-Mask disk cache & KV-cache cooldown
│   │   ├── rule_summary.go              # Zero-cost deterministic checkpoint compactor
│   │   ├── llm_summary.go               # 6-section LLM summarizer with automatic RuleCheckpoint fallback
│   │   ├── prompts/compact.md           # Embedded high-fidelity compaction prompt
│   │   └── compactor_test.go            # 5 race unit tests
│   ├── router/
│   │   ├── router.go                    # Dynamic model selector, task complexity classifier, live hot-swap & escalation
│   │   └── router_test.go               # 2 race unit tests
│   ├── skills/
│   │   ├── registry.go                  # Progressive-disclosure YAML-frontmatter Skill Registry + external --skills-dir hot-override
│   │   ├── hooks.go                     # v10 Event-Driven Domain-Agnostic Runtime Skill Hooks (--skill-mode hooks, 0 local tools)
│   │   ├── builtin/                     # airline_sop.md, retail_sop.md
│   │   └── registry_test.go, hooks_test.go # Registry & domain-agnostic event hook unit tests
│   ├── service/
│   │   ├── ledger.go                    # Session Entity Ledger (auto-parsed from read/write tool JSON)
│   │   ├── tools.go                     # 3 deterministic Go local tools (policy_check_action, calc_service_math, service_checklist)
│   │   ├── preflight.go                 # Pre-Write Policy Gate (auth/status/basic-economy/anti-premature-transfer)
│   │   └── service_test.go              # Deterministic rule & variant-lookup unit tests
│   └── termination/
│       ├── stopper.go                   # Pluggable Stopper interface: fixed | budget | adaptive (stagnation early-stop)
│       └── stopper_test.go              # 3 race unit tests
├── harbor_adapter/go_harness_agent.py   # Harbor BaseAgent adapter (auto-detects container amd64/arm64 arch)
├── tau2_adapter/
│   ├── go_harness_tau_agent.py          # Sierra tau2-bench HalfDuplexAgent adapter over --serve-stdio + per-sim trace recording
│   ├── run_tau2_eval.py                 # Train/Test split runner with DeepSeek judge routing & auto scorecard generation
│   └── evaluator.py                     # 3-Axis Impossible Triangle Evaluator + Reference-Free Process Auditor + Pareto Gate
├── scripts/
│   ├── eval_ablation.py                 # Local runner + Harbor job aggregator + automatic Failure Taxonomy
│   ├── run_harbor_ablation.sh           # 4-group Terminal-Bench 2.0 ablation runner
│   └── run_head2head_8.sh               # 8-task head-to-head runner (baseline vs go-harness vs terminus-2)
└── Makefile                             # test, build, build-linux-amd64, build-linux-arm64
```

---

## Real Terminal-Bench 2.0 Experimental Results (`deepseek-chat`)

All experiments ran inside real Docker containers via **Harbor (`terminal-bench@2.0`)** with identical model (`deepseek-chat`, `temperature=0`) and official third-party Verifiers.

### 1. Head-to-Head vs Official Harbor Reference Agent (`terminus-2`) — 8 Diverse Tasks

Tasks: `fix-git`, `log-summary-date-ranges`, `openssl-selfsigned-cert`, `git-leak-recovery`, `nginx-request-logging`, `regex-log`, `sqlite-db-truncate`, `sanitize-git-repo`.

| System | Pass@1 | Container Exceptions | Wall Time (8 tasks) | Avg Tokens / Task | KV Cache Hit % | Est. Total Cost |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| `go-agent-harness` (`exp0_baseline`) | 5/8 (62.5%) | 0 | 5m 28s | 161,175 | — | ~\$0.26 |
| `go-agent-harness` (`exp3_full` v2) | 5/8 (62.5%) | 0 | 6m 23s | **121,598** | — | ~\$0.16 |
| `go-agent-harness` (`exp3_full` v4) | **6/8 (75.0%)** | **0** | **~6m** | ~155k | **79.3% – 83.6%** | **~\$0.18** |
| Official `terminus-2` (Harbor built-in) | 6/8 (75.0%) | 1 (`tmux` build fail) | 13m 13s | 253,005 | — | ~\$0.55+ |

### 2. Compaction Ablation on Heavy Long-Horizon Tasks (5 Tasks, `tb2_v3`)

| Preset | Avg Total Tokens | Hit 300k Token Cap | Spills | Folds | Per-Step Token Reduction |
| :--- | :---: | :---: | :---: | :---: | :---: |
| `exp0_baseline` | 240,892 | 3/5 tasks | 0 | 0 | Baseline |
| `exp3_full` (`HybridCompactor`) | **113,216 (-53%)** | **0/5 tasks** | 57 | 109 | **-59% on `build-pmars` (40 steps vs 27)** |

### 3. Generalization on 10 Brand-New Held-Out Tasks (`heldout10_v5` + `retry_v5_3`, Zero Overfitting)

- **Held-out Pass@1**: **5/10 (50.0%)** (`constraints-scheduling` 8 steps / \$0.0069, `multi-source-data-merger` 8 steps / \$0.0085, `cancel-async-tasks` 39 steps, `db-wal-recovery` 17 steps / -62% tokens after anti-`cat` fix, `git-multibranch` 39 steps after Stagnation Guard)
- **KV Cache Hit Rate**: **81.1% – 82.3%** across 279+ compactions and 192+ disk spills
- **Combined 18-Task Terminal-Bench 2.0 Pass@1**: **11/18 (61.1%)** on non-reasoning `deepseek-chat`

### 4. Cross-Benchmark Validation, Termination Ablation & Dynamic Model Routing on SWE-bench Verified (`swebench-verified@1.0`)

Across **10 distinct real-world GitHub repos** (Django, Sphinx, SymPy, Xarray, Pytest), the full v7 stack achieves **8/10 (80.0% Pass@1)** with **0 container exceptions** and **90.6%–95.5% KV Cache hit rate**:

#### A. Controlled Termination & Compaction Ablation (4 Initially Unsolved SWE-bench Tasks)
Tasks: `django__django-15098`, `django__django-15695`, `sphinx-doc__sphinx-8593`, `sympy__sympy-13852`.

| Strategy | Config | Pass@1 | Avg Steps | KV Cache Hit % | Total Cost (4 tasks) | Key Outcome |
| :--- | :--- | :---: | :---: | :---: | :---: | :--- |
| **`fixed`** | `max_steps=40`, 6K mask | 0/4 | 40.0 | 81.2% | \$0.1300 | All 4 hit hard step cap |
| **`budget`** | `max_steps=80`, 6K mask | 0/4 | 80.0 | 81.0% | \$0.2980 | 6K mask caused read-forget-reread amnesia loop (2.3× wasted cost) |
| **`adaptive v1`** | `max_steps=80`, 6K mask, `stop@12` | 0/4 | **12.0** | 80.8% | **\$0.0318** | Caught amnesia loop early (`stagnation_stop`), **-89.3% cost** vs `budget` |
| **`adaptive v2`** | `max_steps=80`, **32K mask**, `stop@18` | **2/4 (50%)** | 35.2 | **92.7%** | **\$0.1352** | Solved `django-15098` (29 steps, \$0.024) & `sphinx-8593` (**76 steps**, \$0.084); early-stopped 2 stuck tasks at step 18 (-83% cost) |
| **`v7 auto-router`** | `adaptive` + `model-mode=auto` on remaining 2 hard tasks | **2/2 (100%)** | 32.0 | 85.3% | \$0.3206 | Auto-routed `django-15695` (29 steps) & `sympy-13852` (35 steps) to `deepseek-reasoner` → **5/5 (100%)** on first 5 repos |

#### B. Zero-Tuning Held-Out Validation on 5 Brand-New SWE-bench Verified Repos (`swebench5_heldout_v7`)
- **Held-out Pass@1**: **3/5 (60.0%)**, `0` exceptions, total cost **\$0.3473**, **90.6%–94.4% KV Cache** on all 5 repos:
  - `pytest-dev__pytest-5809`: **PASS** (16 steps on fast `deepseek-chat`, **\$0.0126**, 94.4% cache)
  - `sympy__sympy-13798`: **PASS** (27 steps, classified `score=7` → `deepseek-reasoner`, 94.0% cache)
  - `sympy__sympy-18211`: **PASS** (42 steps, **live mid-run hot-swap** at step 12: `deepseek-chat` → `deepseek-reasoner` on `stagnation_nudge`, 90.6% cache)
- **Apple Silicon Systems Trick**: Running `CGO_ENABLED=0 GOARCH=arm64` static binary inside `linux/amd64` SWE-bench containers bypasses `qemu-x86_64` Go 1.26 GC emulation bugs and runs natively on the Colima `arm64` Linux kernel at full hardware speed (0 crashes).

### 5. Non-Coding Enterprise SOP Validation & 3-Axis Ablation on Sierra `tau2-bench` (`deepseek-chat`)

Using `--serve-stdio` + `tau2_adapter/`, the exact same compiled Go binary runs on Sierra's multi-turn customer-service SOP domains (Airline & Retail) with deterministic database-state verification and **94%–95.3% KV Cache hit rate**:

| Benchmark Split | Config | Valid Pass@1 | Read / Write Acc | Total Cost | KV Cache | Key Finding |
| :--- | :--- | :---: | :---: | :---: | :---: | :--- |
| **Airline Full (50 tasks)** | Bare `--serve-stdio` | **37/44 (84.1%)** | 97.7% / 70.6% | \$0.5805 | 94.0% | Read nearly perfect; failures concentrated in policy writes |
| **Airline `test` (20)** | **Bare (`--enable-skills=false`)** | **16/19 (84.2%)** | 97.1% / 63.2% | **\$0.1941** | 94.1% | Strong zero-leakage baseline |
| **Airline `test` (20)** | CS Skills v1 (naive forced tools) | 15/19 (78.9%) | 94.1% / 47.4% | \$0.4451 | 94.4% | **Caught Over-Harnessing (`DOMINATED`)**: 133 local calls + `basic_economy` upgrade bug |
| **Airline `test` (20)** | **CS Skills v3** (`train`-fixed + P0 Gate) | **16/19 (84.2%)** | 94.1% / **73.7% (+10.5% vs Bare)** | \$0.3028 (-32% vs v1) | **95.3%** | Local calls **133 → 38 (-71%)**, **P0 = 0**, fixed `Task 22` & `Task 44` |
| **Retail `test` (20)** | Bare vs CS v3 | **13/15 (86.7%)** vs 12/15 (80.0%) | Write 91.7% vs 87.5% | \$0.2682 vs \$0.3734 | 93.9% vs **95.1%** | 3-Axis Auditor caught `LOCAL_TOOL_BLOAT` (5.3/task) on `find_variant` |
| **Airline `train` (30): v1 → v3** | Orthogonal Tools + P0 Pre-Write Gate | 22/25 (88.0%) | Write **62.5% → 75.0% (+12.5%)** | **\$0.54 → \$0.47 (-14%)** | **95.4%** | Local calls **126 → 49 (-61%)**, **P0 = 0**, **Premature Transfers = 0** |
| **Retail `train` (20): v2** | Orthogonal Tools + `find_variant` | **12/13 (92.3%)** | **100.0% / 94.7%** | \$0.4095 | **95.0%** | Fixed multi-item variant confusion (`Task 20` 0→1) |
| **v10 3-Domain `train` (36 valid)** | **Bare → Hook v3** (`--skill-mode hooks`, 0 local tools) | 27/36 (75.0%) → **35/36 (97.2%)** | Airline 100% / Retail 100% / Telecom 99.2% | \$0.6959 → \$0.7502 (**\$0.0214/pass, -17%**) | 94.5% | Zero domain hardcoding; P0 1→**0**; Telecom 53.3%→**93.3%** |
| **v10 3-Domain `test` (49 valid, blind)** | **Bare → Hook v3** (Airline 19 + Retail 15 + Telecom 15) | 35/49 (71.4%) → **42/49 (85.7%, +14.3%)** | Telecom Write 89.9% → **100.0%** | \$0.6958 → \$0.7303 (**\$0.0174/pass, -12.5%**) | **95.3%** | **Telecom `test` 40.0% → 100.0% (15/15, `DOMINATES`: -0.8 steps, -\$0.0037)** |

---

## Real Trace-Driven Engineering Postmortems

> Full v0 → v5 iteration timeline and engineering lessons learned (in Chinese): [docs/ITERATION_NOTES.md](docs/ITERATION_NOTES.md)

Every major safeguard in this repo came directly from inspecting failing Terminal-Bench 2.0 `trace.jsonl` logs rather than guesswork:

1. **Verify Gate Bypass via `bash` Redirect (`break-filter-js-from-html`)**: Model overwrote `/app/out.html` via `cat > out.html` (`exit_code=0`), fooling the naive Verify Gate into treating a file write as a passing check. **Fix**: Added `WorkspaceMutationMiddleware` taking a lightweight directory fingerprint before/after non-readonly tools.
2. **Stale Working Directory Inode (`build-pmars`)**: Model deleted and recreated `/app`, causing subsequent `exec.Command` with relative `cmd.Dir="."` to fail with `chdir ENOENT (exit=-1)` on steps 37–40. **Fix**: Resolve absolute `WorkDir` at startup + `safeWorkDir()` recovery check.
3. **Silent Parameter Alias Drop (`build-cython-ext`)**: Model passed `"timeout": 300` instead of `"timeout_sec": 300`, silently falling back to 60s and killing `pip install`. **Fix**: Support both `timeout_sec` and `timeout` aliases.
4. **8K Output Truncation Context Poisoning (`regex-log`)**: When `deepseek-chat` hit `finish_reason == "length"` (8,192 tokens of broken JSON), appending that truncated assistant message poisoned the context (+8k/turn, blowing 313k tokens in 11 steps). **Fix**: Intercept `finish_reason == "length"` before appending, drop truncated garbage, inject concise retry hint (stabilized prompt at 4.6k tokens).
5. **Circuit-Breaker Self-Lockout (`adaptive-rejection-sampler`, `regex-log`)**: Blocking a repeated timeout/success without resetting the streak counter locked the agent out for 13–36 consecutive turns. **Fix**: Reset streak after blocking once + added regression tests.
6. **Spill-File `cat` Recursion & Analysis Paralysis (`db-wal-recovery`, `git-multibranch`)**: Model ran `cat /tmp/harness_spill/step_15_bash.log` (re-spilling into `step_23_bash.log`), and spent 10 straight read-only turns re-checking unchanged configs. **Fix**: Explicit anti-`cat` spill guidance + `Read-Only Stagnation Guard` nudging after 6 non-mutating turns.

---

## Quick Start

### 1. Run Unit Tests & Build Static Binaries
```bash
go test -v -race ./...
make build build-linux-amd64 build-linux-arm64
```

### 2. Local Quick Smoke Test (No Docker Required)
```bash
export OPENAI_BASE_URL="https://api.deepseek.com/v1"
export OPENAI_API_KEY="sk-..."
python3 scripts/eval_ablation.py run --presets exp0_baseline,exp3_full
```

### 3. Run Harbor + Terminal-Bench 2.0 Head-to-Head
```bash
# Requires Docker (e.g. Colima/OrbStack) and Harbor (`uv tool install harbor`)
OPENAI_API_KEY="sk-..." DEEPSEEK_API_KEY="sk-..." \
  ./scripts/run_head2head_8.sh h2h8
```
