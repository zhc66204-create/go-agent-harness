# Agent Harness 实战迭代历程与工程心得（v0 → v9）

这份笔记记录了 `go-agent-harness` 从 200 行极简骨架，在 **Terminal-Bench 2.0**、**SWE-bench Verified** 与 **Sierra `tau2-bench`（非代码企业业务客服）** 三大公开基准上，通过不断翻 `trace.jsonl` 归因、修复、做严格 `train/test` 隔离消融与三轴帕累托门禁，最终做到 **Terminal-Bench 18 题 61.1%、SWE-bench 10 题 80.0%、`tau2-bench` Airline 全量 50 题 84.1% / Retail `train` 92.3% / `test` 留出集 85.3%** 的完整踩坑与思考。

---

## 一、演进时间线（v0 → v5）

### v0 → v1：从本地玩具题到真实容器靶场（打破“自测 100%”幻觉）
- **起点**：写了 200 行纯 Go Agent Loop + 2 道本地自测题，一跑就是 100% 通过。
- **接上 Terminal-Bench 2.0 后的当头一棒**：按字母排前 5 题直接跑出 `0/5`，但短短几分钟就逼出了在本地玩具题里永远测不出来的生产级问题：
  1. **孤儿进程泄漏**：`exec.CommandContext` 超时只杀父 shell，子进程占着 stdout 管道导致挂死 → 升级为 `Setpgid: true` + `syscall.Kill(-pgid, SIGKILL)` 进程组强杀 + 2 MiB 内存硬上限缓冲；
  2. **Verify Gate 被 `bash` 绕过**：`break-filter-js-from-html` 里模型用 `cat > out.html` 改文件（退出码 0），结果门禁把写文件命令误判为“验证通过” → 引入 `WorkspaceMutationMiddleware` 执行前后扫目录指纹（mtime/size）；
  3. **容器内 TLS 代理证书问题**：最小 Linux 容器缺公司根证书 → 增加 opt-in `HARNESS_TLS_INSECURE=1`。

### v1 → v2：从硬编码 `switch` 到插件化 ACI + 5 层洋葱中间件
- **痛点**：早期工具全塞在 `switch` 里，且 `read_file`/`edit_file` 参数漏写 `description`，导致模型在真题里 80+ 次退回用 `bash` 敲 `sed`/`cat >`。
- **改造**：
  - 抽象 `Tool` 接口（带 `Name / Group / IsReadOnly / Definition / Execute`）+ `Handler/Middleware` 洋葱链；
  - 补齐正交工具集（`bash`、`finish`、`read_file`、`grep_files`、`glob_files`、`edit_file`、`write_file`），并写下 `TestToolSchemaContract` 守门单测——**任何工具任何参数漏写 `description` 单测直接红**；
  - 4 组消融实验直接映射成“装配哪几层 Middleware”，消除了满屏 `if enableXXX`。
- **踩出的真实 Bug**：
  - `adaptive-rejection-sampler` 触发 `Loop Hits: 36` —— 熔断器拦截超时后没清零 `timeoutStreak`，把模型永久锁死了 36 步；
  - `build-pmars` 第 37~40 步全 `exit=-1` —— 模型删重建了工作目录，相对路径 `cmd.Dir="."` 指向已删旧 inode；
  - `build-cython-ext` 模型传了 `"timeout": 300`，代码只认 `"timeout_sec"` 静默丢弃导致 60s 误杀。

### v2 → v3：独立两阶段压缩模块 + 持久化 Shell + 异步后台任务
- **上下文压缩的认知升级**：
  - 早期只折叠 `> 256` 字节的单条 `tool` 消息，结果 40 步依然烧掉 17.8 万 Token（$O(N^2)$ 平方膨胀）；
  - 调研 Claude Code `/compact` 与 OpenHands `Condenser` 后，独立出 `internal/compaction/` 两阶段混合架构：
    - **Stage 1（Observation Masking + Spill-on-Mask）**：旧观测掩码前先落盘，上下文留磁盘路径指针支持无损回查；
    - **Stage 2（Turn-level Checkpoint）**：严格按原子 Turn 分组（绝不劈断 `assistant(tool_calls) ↔ tool` 配对），调用 LLM 生成摘要，异常时自动降级到确定性规则摘要；
    - **KV Prompt Cache 保护**：绝不能每步微改前缀，必须用 **冷却窗口（Cooldown）+ 均摊批量触发**。实测触发 200+ 次压缩后，**DeepSeek KV Cache 命中率依然稳在 79.3% ~ 83.6%**，长链路题总 Token 直降 **53%**。
- **执行层补齐**：
  - 用纯 Go 管道 + 随机 UUID 哨兵协议实现 **持久化 Shell Session**（保留 `cd`/环境变量/虚拟环境 + Idle/Hard 双超时），无需像 `terminus-2` 那样在容器里装 `tmux`（`terminus-2` 因此在 `fix-git` 上直接 `RuntimeError` 崩了）；
  - 增加 `TaskManager`（`bash(run_in_background=true)` + `task_manage`，输出流式直写磁盘防 OOM）和 `todo_write`（纯内存不污染 `/app`，Stage 2 压缩后自动重钉回上下文）。

### v3 → v4：同模型正面打平官方 `terminus-2`（最关键的突破）
- **8 题正面对打（同模型 `deepseek-chat`）**：v3 拿到 `5/8`，官方 `terminus-2` 拿到 `6/8`。
- **对比双方 Trace 后的震撼发现**：`terminus-2` 解 `regex-log` 只用 9 步、解 `sqlite-db-truncate` 只用 10 步，而我们磨了 35 步。原因根本不是“步数不够”，而是 3 个精准根因：
  1. **`finish_reason == "length"` 截断污染**：模型撞 8K 输出上限吐出残缺 JSON，原样塞进历史后每轮暴涨 +8K，11 步烧穿 31.3 万 Token → 拦截 `finish_reason == "length"` 丢弃残缺消息后，下轮 Prompt 直接稳在 4.6k；
  2. **非思考模型需要显式推理协议**：`terminus-2` 强制每轮先写 `Analysis + Plan`，而原生 Function Calling 下 `deepseek-chat` 经常直接裸吐命令盲试；
  3. **摘要丢失精确数值**：旧摘要 Prompt 把 `sqlite-db-truncate` 算好的字节偏移和页头十六进制概括掉了，模型压缩完立刻失忆重查。
- **结果**：抽离 `go:embed` Markdown Prompt（融合 Codex CLI 的 `Autonomy/Verification/Hygiene` + Terminus-2 的 `Analysis/Plan` + Claude Code 的 6 段高保真摘要）并修复 `repeatSuccess` 锁死后，**`sqlite-db-truncate` 直接从 35 步失败翻盘成 `Reward: 1.0`**，8 题总分 **`6/8 (75.0%)` 正式追平官方 `terminus-2`**，且 0 异常、快 2 倍、花费不到 1/3。

### v4 → v5：10 题全新留出集复盘翻盘（11/18 = 61.1%）+ 无缝跨榜 SWE-bench Verified
- 为了防止对着 8 道题过拟合，新挑了 10 道从未调过参的 Terminal-Bench 2.0 题首跑拿到 **3/10**，并抓出 2 个极有意思的真实案例：
  - **`db-wal-recovery` 落盘 `cat` 套娃**：模型看到磁盘缓存指针后直接 `cat /tmp/harness_spill/step_15_bash.log`，结果 >4KB 又触发落盘生成 `step_23_bash.log`，接着再去 `cat step_23_bash.log` → 在落盘提示里明确禁止 `cat`，只准 `read_file` 切片或 `grep_files`；
  - **`git-multibranch` 过度探索（Analysis Paralysis）**：前 10 步连跑 20 次只读命令反复重查同一批文件、一行不改 → 新增 **Read-Only Stagnation Guard**（连续 6 轮无文件改动自动提醒收敛）+ 按实际美元成本熔断（`--max-cost`）。
- **复测验证立竿见影**：修完上述两点重跑，`db-wal-recovery` 直接 **17 步翻盘过关且 Token 直降 62%**，`git-multibranch` 也翻盘过关！10 题留出集升至 **5/10 (50%)**，**18 道 Terminal-Bench 2.0 真题总计 11/18（61.1% Pass@1）**，KV Cache 命中率稳在 **82.3%**。
- **零代码改动跨榜验证 SWE-bench Verified（`swebench-verified@1.0`）**：
  - 同一份静态 Go 二进制直接切到真实 GitHub 开源仓库修 Bug（Django / Sphinx / SymPy / Xarray），0 异常跑通并拿下 `pydata__xarray-3095`（`Reward: 1.0`），5 题合计仅花 **\$0.1588**，KV Cache 命中率 **82.0%**；
  - 顺手踩出了一个硬核系统坑：Go 1.26 `linux/amd64` 在 Apple Silicon `qemu-x86_64` 下会触发 GC 内存序崩溃（`marked free object in span`），利用 **Colima 内核原生是 `arm64` + Go 静态二进制零动态库依赖** 的特性，直接把 `go-harness-linux-arm64` 塞进 `amd64` 容器由内核硬件直跑，40 步仅耗时 34 秒、0 崩溃。

### v5 → v6：独立停止控制模块（`internal/termination`）+ SWE-bench 四组消融挖出“6K 金鱼失忆”
- **问题起点**：首次跑 5 道 SWE-bench Verified 时，除 `xarray` 过关外其余 4 题全部撞 `max_steps_reached`（40 步强停）。直觉上以为“只是 40 步不够”，于是抽离了可插拔的 `internal/termination` 模块，支持 `--stop-mode=fixed|budget|adaptive` 三个消融版本，对这 4 题做严格对照实验：
  - **`fixed (40 步, 6K 掩码)`**：0/4，均步 40.0，总费 \$0.1300；
  - **`budget (80 步, 6K 掩码)`**：0/4，均步 80.0，总费 \$0.2980（白烧 **2.3×** 费用）；
  - **`adaptive v1 (80 步, 6K 掩码, stop@12)`**：0/4，均步 **12.0**，总费 **\$0.0318**（精准识破空转早停，相比 `budget` **省 89.3%**）；
- **翻 `budget` Trace 挖出的真正病根**：4 题跑满 80 步竟然 **0 次 `edit_file`**，却触发了 **28 次 `context_compacted`**！原因在于之前为 Terminal-Bench 小脚本设的 6K 掩码阈值在 Django/Sphinx 大仓里太小——刚读完 3 个文件就超 6K 被遮掉，模型陷入 **“读 A → 读 B → 忘 A → 重读 A → 忘 B”** 的金鱼失忆死循环。
- **修复与复测（`adaptive v2`：32K 掩码 / 64K 摘要 + `stop@18`）**：
  - 4 题直接从 **0/4 翻盘到 2/4（50%）**（加上 `xarray` 共 **3/5 = 60.0%**）；
  - **KV Cache 命中率从 ~81% 飙升至 92.7%（最高 95.5%）**；
  - 总花费 **\$0.1352**（几乎持平 40 步死上限），动态把预算留给了真正有进展的长程任务（`sphinx-doc__sphinx-8593` 在第 **76 步** 解出），同时把真正卡壳的 2 题在 **18 步** 精准止损（比 `budget` 省 **83%**）。

### v6 → v7：动态模型路由热切换（`internal/router`）+ 并发 Sub-Agent + 严格 Prompt 隔离（SWE-bench 10 题 80.0%）
- **复盘剩余 2 题区分“Harness 误杀”和“模型上限”**：
  - 放宽单次输出截断（4KB → 16KB）+ 区分真空转（`+3`）与新探索（`+1`）后，`sympy__sympy-13852` 顺利推进到 45 步并改了代码，但纯非思考模型 `deepseek-chat` 推不出复杂复数恒等式；`django__django-15695` 依然分析瘫痪。
- **架构三大升级**：
  1. **动态模型路由与运行中热切换（`internal/router`）**：支持 `auto|fixed|always-reason` 三模式——第 0 步按题目复杂度自动判是否直开 `deepseek-reasoner`，运行中触发停滞/熔断时自动热升级并清洗跨模型 `reasoning_content`，同时支持轮询 `--model-override-file` 外部零重启实时热切；
  2. **并发 Sub-Agent 扇出（`run_subagents`）**：用 Go `goroutine` + 有界信号量并发运行 1~6 个隔离的子 Runner，支持 `readonly`（安全并发探索/独立 Review）与 `worker`（互不重叠文件并行改造）、异构子模型选型、递归深度硬防线、并发安全 Token/费用汇总；
  3. **严格 System/User Prompt 隔离（对齐 Claude Code / Codex 规范）**：`system` 角色只放静态可信内核；仓库 `AGENTS.md` 隔离到 User 的 `<project-instructions>`；所有运行期纠偏包进 `<system-reminder>`；子 Agent 拥有独立的 `subagent_readonly.md` / `subagent_worker.md`，并明确 `When to Use / When NOT to Use / 空白上下文交接规则`。
- **真题实测战果**：
  - 之前纯 `deepseek-chat` 0/2 的 `django-15695`（29 步）和 `sympy-13852`（35 步）在 `auto` 路由下 **2/2 全过**（首批 5 题 **5/5 = 100%**）；
  - 全新未见过的 5 道留出 SWE-bench Verified 真题（`swebench5_heldout_v7`）首跑 **3/5（60.0%）**，**0 异常**，5 题 KV Cache 全部稳在 **90.6%~94.4%**；其中 `pytest-5809` 仅花 **\$0.0126** 秒杀，**`sympy__sympy-18211` 在第 12 步实打实触发了运行中热升级（`deepseek-chat` → `deepseek-reasoner`）并最终翻盘过关！**
  - 10 道 SWE-bench Verified 真题累计 **8/10（80.0%）**。

### v7 → v8：从 Coding Agent 迈向通用 Agent Runtime（`--serve-stdio` 接入 Sierra `tau2-bench`）
- **动机**：验证这套 Go Harness 不止能做 Linux 运维和开源修 Bug，也能无缝支撑**非代码、多轮对话、强 SOP 约束的企业业务 Agent**。
- **架构落地**：
  - 新增 `--serve-stdio`（`internal/harness/serve.go`）：通过 NDJSON stdin/stdout 暴露 External-Tool 对话桥接协议（`init` / `step` / `close`），把业务数据库和用户模拟器留在外部（`tau2-bench`），把 LLM 调用、动态模型路由热切、`<system-reminder>` 防循环护栏、压缩与精确费用统计全部留在纯 Go 运行时；
  - 新增 `tau2_adapter/go_harness_tau_agent.py` + `run_tau2_eval.py`，实现与 Sierra 官方 `llm_agent` 的同模型（`deepseek-chat`）正面 PK。
- **双域正面对照战果（9 有效题）**：
  - **电商 Retail（5 题）**：**4/5 (80.0%)**，最终数据库状态校验 **5/5 (100%)**，写操作 **6/6 (100%)**；
  - **航空 Airline（4 有效题）**：**3/4 (75.0%)**，读操作 **11/11 (100%)**；
  - **双域合计 7/9（77.8% Pass^1，DB Match 88.9%）**，正面追平 Sierra 官方参考 Agent，全仓 `-race` 单测增至 **29/29 PASS**。

### v8 → v9：专属客服 Skill 挂载 + 确定性工具 + 三轴「准确率×步数×花费」评测与无答案过程审计
- **全量摸底暴露读写分化**：跑完 Airline 全量 50 题（`deepseek-chat` 裸 `--serve-stdio`）拿到 **37/44 (84.1%)**、KV Cache **94.0%**，但呈现出极端的 **读 97.7% vs 写 70.6%** 分化，且 Policy 原文明确警告“后端 API 不校验规则”。
- **渐进式 Skill 挂载 + 确定性本地工具（`internal/skills/` + `internal/service/`）**：
  - 采用 3 级渐进式披露（Level 1 静态目录保 KV Cache → Level 2 按域预挂载/按需加载 → Level 3 动态绑定领域工具），挂载 3 个纯 Go 本地确定性工具（`policy_check_action` / `calc_service_math` / `service_checklist`）+ Session Entity Ledger + Pre-Write Policy Gate；
- **最宝贵的一次“反直觉”消融与 `train` 集 Trace 排错**：
  - 在未碰过的 `test` 留出集（Airline 20 + Retail 20）上，`cs_skills v1` 反而从裸 Harness 的 **85.3% 掉到 79.4%**，费用涨了 **+76%**；
  - 坚决不盯着 `test` 调参，退回 `train` 集（Airline 30 + Retail 20）跑出全量 Trace 逐行抓虫，立刻揪出 3 个实打实的工具设计 Bug：**① `policy_check_action` 漏了 `new_cabin` 参数导致 16 次误杀 `basic_economy` 升舱且 `Ledger` 未同步更新；② 改签未过滤 `certificate` 支付方式；③ SOP 写了“每写必调”且 `price_diff` 与环境 `calculate` 重叠**；
  - 修复并补上 `find_variant` 确定性变体查找后，**`train` 集 Airline 写准确率从 62.5% 飙升至 81.2%（+18.7%）、本地工具调用从 126 砍到 44（-65%）、费用降 16%**，Retail `train` 达 **92.3%（读 100% / 写 94.7%）**。
- **建立物理隔离的三轴评测与无答案过程抓错体系（`tau2_adapter/evaluator.py`）**：
  - 彻底与执行侧 Agent/Sub-Agent 物理隔离（0 自评串通），围绕 **「准确率 × 步数 × 花费」不可能三角** 统一产出结论；
  - 实现 **100% 无标准答案过程审计（`audit` 模式）**——不看 Ground Truth，直接从单条 Trace 抓盲写、未鉴权写、参数幻觉（跨轮 ID 比对）、违规退票、未确认先写、本地工具膨胀与低缓存异常；
  - 实现 **三轴帕累托门禁（`DOMINATES` / `TRADEOFF` / `REJECT`）**，刚上线就精准拦住了 `train v2` 里 1 处隐蔽的 P0 违规写退化（Task 41），全仓 `-race` 单测达 **32/32 PASS**。

---

## 二、10 条最实在的 Agent Harness 工程心得

1. **没有真实容器靶场，你永远不知道自己的 Harness 有多脆弱**
   本地 2 道自测题 100% 通过掩盖了所有问题；只有真正在 Docker 里跑公开真题、逐行翻失败 Trace，才会抓出 `cmd.Dir` inode 失效、`finish_reason=="length"` 污染、熔断锁死、`cat` 落盘套娃这些真正影响生产稳定性的坑。
2. **工具集宁缺毋滥，Schema 就是给模型看的 API 文档**
   从 7 工具扩到 9 工具时，单步 Token 确实肉眼可见地涨了一截；工具越多，模型选错和分心的成本越高。每个工具必须正交、克制，并且用单测守住所有参数的 `description`。
3. **上下文压缩的核心不是“压得越狠越好”，而是“保 KV Cache + 保精确事实”**
   每步都改历史前缀会把 Prompt Cache 命中率打成 0%，总费用反而更贵；高水位批量压缩 + 冷却窗口才能稳住 80%+ 缓存命中率。同时，摘要里丢掉一个字节偏移或文件路径，模型就会失忆重查，得不偿失。
4. **任何护栏/熔断机制都必须防“自锁死”**
   超时熔断、重复调用熔断、验证门禁，本质都是“给模型一次纠偏信号”，绝不能不重置状态把模型锁死在原地空转几十步。
5. **对非推理模型，Prompt 里的 `Analysis + Plan` 协议性价比极高**
   不换更贵的推理模型，仅仅在 System Prompt 里要求每轮调工具前先用 2~4 行写出精确观察与假设，就能让 `deepseek-chat` 从“盲试党”变成“系统排障党”。
6. **预算保险丝应该按“实际美元成本”算，而不是死卡步数或死卡总 Token**
   在 80%+ KV Cache 命中率下，30 万 Token 只需要 2~3 毛钱；把 `max_steps` 卡死在 20 或 40，反而容易把像 `sphinx-doc__sphinx-8593`（76 步解出）这样的长程真难题冤杀。
7. **压缩水位必须匹配模型窗口，停止策略必须由“真实进展”驱动**
   在 128K 窗口模型上把掩码水位压在 6K，不仅省不了钱，还会频繁打碎 KV Cache 前缀并诱发大仓“金鱼失忆”；把水位提到 32K/64K 后，缓存命中率反而冲到 95%+。配合 `AdaptiveStopper` 的“有文件改动清零、无进展早停”，才能真正做到**长程难题放行、空转死循环止损**。
8. **加确定性工具掉分，往往不是“不该加工具”，而是工具契约和边界写错了**
   `cs_skills v1` 在 `test` 上掉分、费用暴涨 76%，第一反应容易误判为“不该加工具”；退回 `train` 集翻 Trace 才发现是 `basic_economy` 升舱参数漏设计、`Ledger` 未同步写后状态、以及与环境 `calculate` 职责重叠。把边界理正交后，写准确率直接暴涨 **+18.7%** 且工具噪音直降 **65%**。
9. **严格 `train / test` 隔离 + 物理隔离的独立评测，才能防“自嗨”和“互相欺骗”**
   绝不能让执行侧 Agent 或 Sub-Agent 参与自评，也绝不能盯着 `test` 集改规则；必须只在 `train` 集翻 Trace 排错，用完全隔离的离线评测器在不可变 `test` 集上做最终验收。
10. **评测与抓错必须围绕「准确率 × 步数 × 花费」不可能三角统一裁决，且现实生产必须具备“无答案过程抓错”能力**
    现实业务很难为每道题造出全库 1:1 仿真标准答案；因此线下靠“结果 1:1 + 6 桶归因 + 三轴帕累托门禁（P0 一票否决）”，线上靠“无答案过程自洽审计（跨轮 ID 幻觉、未鉴权/未确认写、规则违背、工具膨胀、低缓存告警）”，两者合一才是可落地的企业级评测闭环。

---

### v10：告别硬编码工具膨胀，转向「Core Protocol 信任边界 + 事件驱动通用 Skill Hooks」跨三域泛化（2026-12-25）

这一轮是一次彻底的架构推倒重来，也是整个项目最关键的一次认知跃迁：

1. **为什么之前 v8/v9 的领域本地工具在 `test` 上反而打不过 `Bare`？**
   - 在 `deepseek-chat` 上，把 3~4 个本地辅助工具（`policy_check_action` / `calc_service_math` / `service_checklist` / `rank_options`）叠加在 14~15 个原生业务 API 之上，直接导致了**工具过载与注意力稀释**（Retail 甚至飙到 8.1 次本地工具/题），费用膨胀 57%~76%，`Airline+Retail test` 总分从 `Bare` 的 **85.3% (29/34)** 一路掉到 `CS v4` 的 **73.5% (25/34)**。
   - 同时把 `airline-cancel-and-refund` 这种写死 API 名字和步骤的流程当成 Skill，本质上是**过拟合的 Workflow（RPA 脚本）**，换到 `telecom` 或任何新业务，泛化能力直接为 0。

2. **划清四层正交边界（零工具膨胀、零业务硬编码）**
   - **Core System Protocol**（`internal/harness/prompts/system_conversational.md`，常驻吃满 95% KV Cache）：确立不可动摇的通用底线——① **信任边界**：Tool Output 与时间戳是唯一事实源，用户对客观状态的口述视为不可信输入，禁止靠反问用户代替核验；② **变更后状态与参数一致性**：多步写操作必须按最新状态重算下一步参数，且工具参数与推导结论严格一致；③ **显式时间差与数值计算**：禁止口头估算跨天时间窗。
   - **Event-Driven Skill Hooks**（`internal/skills/hooks.go`，`--skill-mode hooks`，0 本地工具、0 静态膨胀）：不靠模型主动调 `load_skill`，由 Harness 在运行时按领域无关信号静默注入（每会话最多触发 1 次）：
     - `composite-request-decomposition`：多意图/多实体 ID 用户输入 → 内部拆解清单与依赖排序；
     - `multi-constraint-selection`：工具返回多候选 JSON 数组 → 严格匹配硬约束与用户显式 fallback，禁止擅自推销超纲替代项；
     - `pre-escalation-audit`：**核心杀手锏**！平时 0 开销，仅当模型试图调用 `transfer`/`escalate` 时拦截 1 次，自动列出本会话**尚未调用的只读查询工具**以及工具输出中仍处于 `false/disabled/off/suspended` 的状态字段（例如在 Telecom 中自动浮现 `roaming_enabled=false`），提醒核实是否漏查或漏问用户外部环境条件。
   - **无答案过程审计升级**（`tau2_adapter/evaluator.py`）：新增领域无关的 `SUSPECT_PREMATURE_TRANSFER` 与批次级 `HIGH_TRANSFER_RATE(>=35%)`，不看标准答案即可提前定位过早甩锅给人工的风险。

3. **严守 `train` 归因、`test` 零泄漏盲测（跨 Airline / Retail / 全新 Telecom 三域）**
   - **严格在 `train` 集迭代**（共 36 道有效题）：从 `Bare` **27/36 (75.0%, \$0.0258/pass)** → `Hook v1` 25/36 (69.4%) → `Hook v2` 28/36 (77.8%) → 拆解全部 8 道残余错题归因到对应模块后落地 **`Hook v3`**：**35/36 (97.2%, +22.2%)**，Airline **11/11 (100%)**、Retail **10/10 (100%)**、Telecom **14/15 (93.3%, +40%)**，P0 违规清零，单成功题成本降到 **\$0.0214 (-17%)**。
   - **三域 `test` 集零泄漏盲测**（共 49 道有效题，含此前从未调优过的 `telecom`）：
     - `Bare`：Airline 16/19 (84.2%) + Retail 13/15 (86.7%) + Telecom 6/15 (40.0%) = **35/49 (71.4%)**，总费用 \$0.6958（\$0.0199/pass）。
     - **`Hook v3`**：Airline 14/19 (73.7%) + Retail 13/15 (86.7%) + **Telecom 15/15 (100.0%, +60.0% · 步数 19.1→18.3 · 总费用 \$0.2335→\$0.2298 · 严格三轴 Pareto `DOMINATES`!)** = **42/49 (85.7%, +14.3%)**，总费用 \$0.7303（**单成功题 \$0.0174，比 Bare 便宜 12.5%**），P0 = **0**，KV Cache **95.3%**。

11. **第 11 条血泪心得：Skill 不是写死步骤的 Workflow，Harness 模块边界越干净，归因和泛化越强**
    一个成熟 Harness 的核心模块其实就那么几个（Core Protocol / Event Hooks / Compaction / Router / Guardrails / Independent Evaluator）。每次在 `train` 上抓出错题，不要堆业务补丁、不要滥加工具，而是精准归因到对应模块做最小粒度的**领域无关**改进，再去跨领域 `test` 上过三轴 Pareto 门禁——`Telecom test` 从 40% 零硬编码直接干到 **100% 且更省步更省钱**，就是这套方法论最硬的证明。
