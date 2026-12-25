# go-agent-harness

[English](README.md) | 简体中文

[![HuggingFace Dataset](https://img.shields.io/badge/🤗%20Dataset-go--agent--harness--trajectories-yellow)](https://huggingface.co/datasets/haicha-aaa/go-agent-harness-trajectories)

一个**零外部依赖、纯 Go 标准库从零手搭**的生产级 **Agent Runtime / Harness**。同一份静态二进制横跨三大公开基准做严格消融与跨领域泛化验证：**Terminal-Bench 2.0**（Linux/DevOps 容器排障）、**SWE-bench Verified**（开源大仓修 Bug）与 **Sierra `tau2-bench`**（非代码企业客服：Airline / Retail / Telecom 三域）。

> 完整架构思考、4 次核心大迭代与面试复盘心得：[docs/ITERATION_NOTES.md](docs/ITERATION_NOTES.md)

---

## 核心特性

- **零外部依赖（`go.mod` 仅标准库）**：交叉编译成 ~8MB 静态 Linux 二进制（`amd64` / `arm64`），直接丢进任意最小 Docker 容器即跑，无 Python/tmux 环境依赖崩溃。
- **9 工具正交 ACI + Schema 契约守门单测**：读写分离的正交工具集（`bash`、`finish`、`read_file`、`grep_files`、`glob_files`、`edit_file`、`write_file`、`task_manage`、`todo_write`），由 `TestToolSchemaContract` 守门确保每个参数均有完整 `type` 与 `description`。
- **5 层洋葱执行中间件**：按消融预设声明式装配（`ValidateArgs` → `LoopBreaker` → `WorkspaceMutation` → `OutputCompaction` → `Tool.Execute`），内置目录指纹校验防止 `cat >` 绕过 Verify Gate。
- **持久化 Shell Session + 异步后台任务池**：
  - 单条长生命周期 `bash` 进程，通过随机 UUID 哨兵协议保留 `cd`/环境变量/虚拟环境，配合 Idle/Hard 双超时与 `Setpgid` + `-pgid SIGKILL` 进程组强杀，零孤儿进程泄漏。
  - `bash(run_in_background=true)` + `task_manage(wait|logs|kill|list)`，长输出流式落盘至 `/tmp/harness_tasks/` 防 OOM。
- **两阶段 KV-Cache 友好上下文压缩（`internal/compaction`）**：
  - **Stage 1（Observation Masking + Spill-on-Mask）**：32K 高水位触发、保留最近 10 轮，掩码前落盘至 `/tmp/harness_spill/` 留磁盘指针无损回查，保住 **82%–96.6% KV Prompt Cache 命中率**。
  - **Stage 2（LLMSummary → RuleCheckpoint 降级）**：64K 水位按原子 Turn 分组做 6 段高保真摘要，绝不劈断 `assistant(tool_calls) ↔ tool` 配对，压缩后自动重钉 `todo_write` 规划清单。
- **可插拔停止控制器（`internal/termination`）**：支持 `--stop-mode=fixed|budget|adaptive` 消融对照，融合真实美元成本/耗时上限与进展驱动早停（空转 `+3` vs 新探索 `+1`），兼顾长程难题放行与死循环止损。
- **动态模型路由与运行中热切换（`internal/router`）**：支持 `--model-mode=auto|fixed|always-reason`——第 0 步按复杂度选模型（`deepseek-chat` vs `deepseek-reasoner`），运行中遇停滞自动热升级并清洗跨模型 `reasoning_content`，支持轮询 `--model-override-file` 外部零重启实时热切与精确分模型 USD 计费。
- **并发 Sub-Agent 扇出（`run_subagents`）**：纯 Go `goroutine` + 有界信号量并发运行 1–6 个隔离 Runner（`readonly` 只读探索/Review vs `worker` 互不重叠文件编辑），支持异构子模型选型、递归深度硬防线与并发安全 Token/费用汇总。
- **严格 System/User Prompt 隔离 + 信任边界**：静态可信 `system` 前缀保 90%+ KV Cache；明确 **Tool Output = 唯一事实源**（用户口述客观状态不可信）；不可信仓库 `AGENTS.md` 隔离至 `<project-instructions>`；运行时纠偏统一包进 `<system-reminder>`。
- **外部工具对话桥接（`--serve-stdio`）+ 事件驱动领域无关 Skill Hooks（`--skill-mode hooks`）**：通过 NDJSON stdin/stdout 无缝接入 Sierra `tau2-bench` 等多轮企业对话环境；0 额外本地工具、0 业务硬编码，按运行时信号静默触发 `composite-request-decomposition`、`multi-constraint-selection` 与 **`pre-escalation-audit`**（转人工前自动检查未调只读工具及工具 JSON 中 `false/disabled` 状态字段）。
- **物理隔离的三轴评测器与无答案过程审计（`tau2_adapter/evaluator.py`）**：与执行侧完全隔离，围绕 **「准确率/安全 × 步数 × 花费」不可能三角** 产出 `DOMINATES` / `TRADEOFF` / `REJECT` 帕累托门禁（P0 一票否决），并支持 **100% 无标准答案过程审计（`audit`）**（抓跨轮 ID 幻觉、未确认写、违规取消、过早转人工与高转人工率红旗）。
- **全仓 `-race` 并发安全单测全绿**（`go test -v -race ./...`）。

---

## 项目结构

```text
go-agent-harness/
├── cmd/harness/main.go                  # CLI 入口（支持 --serve-stdio, --skill-mode, --stop-mode, --model-mode）
├── docs/ITERATION_NOTES.md              # 完整架构复盘、4 次大迭代 STAR 总结与三大标杆 Harness 深度拆解
├── internal/
│   ├── harness/                         # Runner、5 层洋葱中间件、--serve-stdio 对话桥接、并发 Sub-Agent、Prompt 隔离
│   ├── compaction/                      # 两阶段混合压缩（Spill-on-Mask + LLMSummary/RuleCheckpoint）
│   ├── termination/                     # 可插拔停止控制器（fixed | budget | adaptive）
│   ├── router/                          # 动态模型路由、复杂度分类、运行中热升级与文件热切
│   ├── skills/                          # 渐进式 Skill 注册表 + v10 事件驱动领域无关 Skill Hooks (hooks.go)
│   ├── service/                         # 兼容 legacy --skill-mode domain 的本地确定性工具与 Entity Ledger
│   ├── tools/                           # 9 工具正交 ACI、持久化 Shell、异步 TaskManager、run_subagents
│   └── llm/                             # OpenAI 兼容客户端、跨模型 reasoning_content 清洗与精确 USD 计费
├── harbor_adapter/go_harness_agent.py   # Harbor BaseAgent 适配器（自动识别容器 amd64/arm64 架构）
├── tau2_adapter/
│   ├── go_harness_tau_agent.py          # Sierra tau2-bench HalfDuplexAgent 适配器
│   ├── run_tau2_eval.py                 # 严格 train/test 切分评测与 DeepSeek Judge 路由
│   └── evaluator.py                     # 物理隔离三轴不可能三角评测器 + 无答案过程审计 + Pareto 门禁
└── scripts/
    ├── export_hf_dataset.py             # 自动脱敏导出 HuggingFace 轨迹与 DPO 偏好配对数据集
    └── eval_ablation.py                 # 本地与 Harbor 消融聚合脚本
```

---

## 三大公开基准实测结果（`deepseek-chat` / `auto` 路由）

### 1. Terminal-Bench 2.0（Linux / DevOps 容器靶场）

* **8 题同模型正面 PK 官方 `terminus-2`**（`deepseek-chat`，`temperature=0`）：

| 系统 | Pass@1 | 容器异常 | 总耗时 (8 题) | 平均 Token / 题 | KV Cache | 总费用 |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| `go-agent-harness` (`exp0_baseline`) | 5/8 (62.5%) | 0 | 5m 28s | 161,175 | — | ~\$0.26 |
| **`go-agent-harness` (`exp3_full` v4)** | **6/8 (75.0%)** | **0** | **~6m** | ~155k | **79.3%–83.6%** | **~\$0.18** |
| 官方 `terminus-2`（Harbor 内置） | 6/8 (75.0%) | 1 (`tmux` 崩) | 13m 13s | 253,005 | — | ~\$0.55+ |

* **长链路压缩消融**：`HybridCompactor` 将平均总 Token 从 `240,892` 降至 **`113,216 (-53%)`**，撞上限从 3/5 降至 **0/5**。
* **10 题全新留出集 + 8 题合计**：**11/18 (61.1% Pass@1)**，KV Cache **82.3%**。

### 2. SWE-bench Verified（10 个真实开源仓库修 Bug）

* **停止控制 + 压缩水位 4 组严格消融**（4 道初始卡壳题）：

| 策略 | 配置 | Pass@1 | 平均步数 | KV Cache | 总费用 | 核心结论 |
| :--- | :--- | :---: | :---: | :---: | :---: | :--- |
| `fixed` | `max_steps=40`, 6K 掩码 | 0/4 | 40.0 | 81.2% | \$0.1300 | 全部撞 40 步死上限 |
| `budget` | `max_steps=80`, 6K 掩码 | 0/4 | 80.0 | 81.0% | \$0.2980 | 6K 水位在大仓诱发“金鱼失忆”（白烧 2.3×） |
| `adaptive v1` | `max_steps=80`, 6K 掩码, `stop@12` | 0/4 | **12.0** | 80.8% | **\$0.0318** | 精准识破空转早停，省 **89.3%** |
| **`adaptive v2`** | `max_steps=80`, **32K 掩码**, `stop@18` | **2/4 (50%)** | 35.2 | **92.7%** | **\$0.1352** | `sphinx-8593` 第 **76 步** 解出，2 道卡壳题 18 步止损 |
| **`v7 auto-router`** | `adaptive` + 动态热切 `deepseek-reasoner` | **2/2 (100%)** | 32.0 | 85.3% | \$0.3206 | 首批 5 仓 **5/5 (100%)** |

* **5 道全新未见过留出仓库**：首跑 **3/5 (60.0%)**，0 异常，KV Cache **90.6%–94.4%**；其中 `sympy__sympy-18211` 在第 12 步实打实触发运行中热升级（`deepseek-chat` → `deepseek-reasoner`）翻盘。**10 仓库累计 8/10 (80.0%)**。

### 3. Sierra `tau2-bench`（非代码企业客服：Airline / Retail / Telecom 三域）

* 严格遵守 **`train` 归因迭代、`test` 零泄漏盲测**，对比 0 工具 `Bare`、带 4 个本地领域工具的 `CS v4`、以及 **v10 领域无关事件驱动 `Hook v3`（0 本地工具、0 业务硬编码）**：

| 数据切分 | 模式 | 准确率 Pass@1 | P0 违规 | 总费用（单成功题成本） | KV Cache | 核心结论 |
| :--- | :--- | :---: | :---: | :---: | :---: | :--- |
| **三域 `train` (36 有效题)** | `Bare` → **`Hook v3`** | 27/36 (75.0%) → **35/36 (97.2%)** | 1 → **0** | \$0.6959 → \$0.7502 (**\$0.0214/pass, -17%**) | 94.5% | Airline **100%** / Retail **100%** / Telecom **93.3%** |
| **三域 `test` 盲测 (49 有效题)** | `Bare` | 35/49 (71.4%) | 0 | \$0.6958 (\$0.0199/pass) | 94.4% | Airline 84.2% / Retail 86.7% / Telecom 40.0% |
| **三域 `test` 盲测 (49 有效题)** | **`Hook v3` (`--skill-mode hooks`)** | **42/49 (85.7%, +14.3%)** | **0** | \$0.7303 (**\$0.0174/pass, -12.5%**) | **95.3%** | **Telecom `test` 40.0% → 100.0% (15/15, 步数 19.1→18.3, 费用 -\$0.0037, 严格 `DOMINATES`!)** |

* **公开轨迹与 DPO 偏好数据集**：已脱敏发布至 HuggingFace Datasets — [`haicha-aaa/go-agent-harness-trajectories`](https://huggingface.co/datasets/haicha-aaa/go-agent-harness-trajectories)（含 **540 条多域完整轨迹** + **69 对同题 `(chosen, rejected)` DPO/PRM 偏好配对**）。

---

## 快速开始

### 1. 运行单测与编译静态二进制
```bash
go test -v -race ./...
make build build-linux-amd64 build-linux-arm64
```

### 2. 运行 `tau2-bench` 三域消融与物理隔离三轴评估
```bash
export OPENAI_API_KEY="sk-..."
export DEEPSEEK_API_KEY="sk-..."

# 零本地工具 + 事件驱动领域无关 Skill Hooks (v10)
python3 tau2_adapter/run_tau2_eval.py \
  --domain telecom --task-split test --num-tasks 15 --skill-mode hooks

# 独立运行 100% 无标准答案过程审计
python3 tau2_adapter/evaluator.py audit results/tau2_runs/<run_name>

# 独立运行三轴 Pareto 门禁对比
python3 tau2_adapter/evaluator.py compare results/tau2_runs/<bare_run> results/tau2_runs/<hooks_run>
```
