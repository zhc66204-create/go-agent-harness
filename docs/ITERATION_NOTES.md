# Agent Harness 工程化实战与架构思考（面试复盘版）

> **30 秒项目定位**：基于纯 Go（零外部依赖）手搭的一套通用 Agent Runtime / Harness，同一份二进制横跨三大公开基准做实证迭代：
> - **Terminal-Bench 2.0（Linux/DevOps 容器靶场）**：18 题 **61.1% (11/18)**；8 题同模型正面打平官方 `terminus-2`（**75.0%**），速度 **2×**、费用 **< 1/3**、0 崩溃。
> - **SWE-bench Verified（开源大仓修 Bug）**：10 题 **80.0% (8/10)**，KV Cache 命中率 **90.6%–95.5%**，支持运行中模型热升级。
> - **Sierra `tau2-bench`（非代码企业客服，Airline / Retail / Telecom 三域）**：`train` 集 **97.2% (35/36)**，严格零泄漏 `test` 盲测 **85.7% (42/49，较 Bare +14.3%)**，其中未调优过的 `Telecom test` 从 **40.0% → 100.0% (15/15)** 且步数更少、总费用更低。

---

## 一、核心架构观：Agent Harness 的 6 个正交模块

很多初学者的误区是把 Agent 问题全塞进 System Prompt 或无脑堆工具。实战下来，一个成熟的 Harness 其实只需要拆清 **6 个正交模块**——边界划清后，任何错题都能精准归因到单一模块，做最小粒度的通用修复：

| 模块 | 职责边界 | 核心工程设计 |
| :--- | :--- | :--- |
| **1. Core Protocol（核心协议层）** | 常驻 System Prompt 的不可动摇底线（100% 吃 KV Cache） | 严格 System/User 隔离；**信任边界（Tool Output = 唯一事实源，User 口述不可信）**；变更后状态与参数一致性；显式算术/时间差检查 |
| **2. ACI & 执行中间件（工具层）** | 工具契约、防挂死、防绕过、防循环 | 5 层洋葱中间件（日志/熔断/目录变更指纹/Verify Gate）；进程组强杀（`Setpgid`）；纯 Go 持久化 Shell（免 `tmux`）；Schema 契约守门单测 |
| **3. 上下文压缩（Compaction）** | 控制长程任务 $O(N^2)$ 成本爆炸，同时**不打碎 KV Cache** | 两阶段混合压缩：Stage 1 观测落盘掩码（Spill-on-Mask）+ Stage 2 原子 Turn 摘要 + 冷却窗口（Cooldown），稳住 82%–96% KV Cache |
| **4. 停止与动态路由（Termination & Router）** | 打破固定步数上限，平衡效果与费用 | 进展驱动的 `AdaptiveStopper`（有代码改动清零、空转早停）+ `internal/router`（按复杂度路由 + 停滞时热切 `deepseek-reasoner` + 外部文件零重启热切） |
| **5. 事件驱动通用 Skill Hooks** | 在**恰好需要的那一刻**静默注入通用方法论（0 额外工具、0 业务硬编码） | 按运行时信号触发（每会话最多 1 次）：多意图拆解、多候选约束匹配、**转人工前漏查自检（`pre-escalation-audit`）** |
| **6. 物理隔离评测器（Evaluator）** | 客观裁决每次迭代是否真有效，防自嗨、防过拟合 | 与执行侧完全隔离；围绕 **准确率 × 步数 × 花费** 不可能三角做 Pareto 门禁；支持线下 1:1 归因 + 线上**无标准答案过程审计** |

---

## 二、4 次最关键的大迭代（STAR 案例库）

### 大迭代 ①：从本地玩具到真实容器靶场，用两阶段压缩 + 执行层重构追平官方 `terminus-2`
* **背景与痛点**：初期 200 行骨架在本地自测题 100% 通过，一接上 **Terminal-Bench 2.0** 真容器靶场立刻 `0/5`，暴露出一堆本地测不出的生产级问题：超时只杀父 shell 导致孤儿进程挂死、`cat > file` 绕过 Verify Gate、模型撞 8K 输出上限吐残缺 JSON 污染上下文（11 步烧穿 31.3 万 Token）、单条折叠导致 40 步仍烧 17.8 万 Token。
* **架构决策**：
  1. **执行层加固**：`Setpgid` 进程组强杀 + 2 MiB 输出上限 + 目录指纹 `WorkspaceMutationMiddleware` + 纯 Go 管道持久化 Shell（保留 `cd`/环境变量，避免了 `terminus-2` 依赖容器装 `tmux` 崩溃的坑）；
  2. **两阶段混合压缩（`internal/compaction`）**：旧工具输出先落盘再掩码（保留路径指针可无损回查）+ 高水位按原子 Turn 摘要 + **Cooldown 冷却窗口保护 KV Cache 前缀**；
  3. **拦截 `finish_reason == "length"`**：丢弃残缺消息防上下文滚雪球，并给非思考模型加上极简 `Analysis + Plan` 协议。
* **量化结果**：
  * 长链路题总 Token 直降 **53%**，触发 200+ 次压缩后 KV Cache 仍稳在 **79.3%–83.6%**；
  * 8 题同模型（`deepseek-chat`）正面打平官方 `terminus-2`（**6/8 = 75.0%**），耗时快 2 倍（6m vs 13m），费用不到 1/3（\$0.18 vs \$0.55+），18 题总分 **61.1%**。

---

### 大迭代 ②：SWE-bench 消融挖出“6K 金鱼失忆”，落地进展驱动停止 + 运行中模型热切（0/4 → 8/10）
* **背景与痛点**：同一二进制零改动切到 **SWE-bench Verified**，除 1 题过关外其余 4 题全撞 40 步强停。直觉以为“步数给太少”，直接翻倍到 80 步反而白烧 2.3× 费用且依然 `0/4`。
* **Trace 根因**：翻 80 步 Trace 发现 4 题竟 **0 次改代码**，却触发了 **28 次压缩**——原来为小脚本设的 6K 掩码水位在 Django/Sphinx 大仓里太小，刚读完 3 个文件就被遮掉，模型陷入 **“读 A → 读 B → 忘 A → 重读 A”的金鱼失忆死循环**。
* **架构决策**：
  1. **压缩水位匹配模型窗口**：从 6K 提到 **32K 掩码 / 64K 摘要**；
  2. **独立 `internal/termination` 模块**：做 4 组严格消融（`fixed` / `budget` / `adaptive v1` / `adaptive v2`），用“真实文件改动”驱动重置停滞计数；
  3. **独立 `internal/router` 动态路由与热切**：简单题用快模型，复杂题或运行中触发停滞时**自动热升级到 `deepseek-reasoner`**（并清洗跨模型 `reasoning_content`），外加并发 `run_subagents` 扇出探索。
* **量化结果**：
  * 4 道卡壳题：`adaptive v2` 直接翻盘 **2/4**（`sphinx-8593` 在第 76 步解出，2 道真卡壳题 18 步止损省 **83%**），**KV Cache 从 81% 飙升至 92.7%–95.5%**；
  * 开启 `auto` 动态路由后，首批 5 题 **5/5 (100%)**；全新 5 道留出题首跑 **3/5**（`sympy-18211` 在第 12 步实打实触发运行中热切翻盘），**10 题总计 8/10 (80.0%)**。

---

### 大迭代 ③：搭建物理隔离的「三轴不可能三角评测 + 无答案过程审计」体系
* **背景与思考**：切入非代码企业客服基准 **Sierra `tau2-bench`**（`--serve-stdio` 桥接）后，暴露了 Agent 工程最核心的评测难题：
  1. **不能让执行侧 Agent 自评**（同一体系下容易互相欺骗）；
  2. **只看准确率会陷入局部最优**（加一堆工具准确率微涨 2%，步数和费用暴涨 80% 反而是负优化）；
  3. **真实生产没有 1:1 仿真数据库标准答案**，怎么在线上抓错？
* **架构落地（`tau2_adapter/evaluator.py`）**：
  1. **三轴不可能三角（Accuracy/Safety × Steps × Cost）+ Pareto 门禁**：每次改动必须过 `DOMINATES / TRADEOFF / REJECT` 裁决，且 **P0 违规写操作一票否决**；
  2. **线下结果 1:1 + 自动 6 桶归因**（P0 违规写 / 过早转人工 / 漏步 / 参数选错 / 支付方式错 / 其他）；
  3. **线上 100% 无标准答案过程审计（`audit` 模式）**：不看 Ground Truth，直接扫 Trace 抓跨轮 ID 幻觉、未鉴权/未确认写、状态机违背、本地工具膨胀、低缓存告警、以及领域无关的 **`SUSPECT_PREMATURE_TRANSFER` / `HIGH_TRANSFER_RATE`**；
  4. **严格 `train / test` 隔离纪律**：绝不看 `test` 调参，所有排错与迭代只在 `train` 上闭环，`test` 只做最终盲测。

---

### 大迭代 ④：推倒“工具过载 & 伪 Skill”，用「Core Protocol 信任边界 + 事件驱动 Skill Hooks」实现跨三域泛化
* **最痛也最有价值的反直觉踩坑**：
  * 早期我们按领域写了 `airline_sop` / `retail_sop` 并挂载了 4 个本地确定性工具，结果在 `test` 集上反被 0 工具的 `Bare` 吊打（`Airline+Retail test` 从 **85.3% 跌到 73.5%**，费用暴涨 **+76%**）。
  * **反思出两个本质错误**：① 在已有 15 个业务 API 上叠加本地辅助工具，引发了**工具过载与注意力稀释**；② 写死业务 API 名字和步骤的 SOP 是过拟合的 **Workflow（RPA 脚本）**，换到新领域 `telecom` 泛化能力为 **0**。
* **架构推倒重来（零工具膨胀、零业务词硬编码）**：
  1. **拆清归因，各归其位**：在 `train` 集逐条拆解剩余 8 道错题，精准收敛成 4 个领域无关根因：
     * 轻信用户口述（信任边界缺失）、多步变更沿用旧状态/参数与推导矛盾、跨天时间差心算错 → **归位到常驻 Core Protocol**（`system_conversational.md`，~90 tokens，100% 吃 KV Cache）；
     * 长链路故障排查漏问用户隐藏上下文就放弃转人工（Telecom 错题 100% 死在这里）→ **归位到事件驱动运行时 Hook（`internal/skills/hooks.go`）**。
  2. **事件驱动静默挂载（`--skill-mode hooks`）**：不暴露 `load_skill` 工具、不增加回合，只在运行时信号触发时静默插 `<system-reminder>`（每会话最多 1 次）。其中核心杀手锏 **`pre-escalation-audit`** 平时 0 开销，仅当模型试图调用 `transfer/escalate` 时拦截 1 次，动态列出**未调用的只读工具**以及工具 JSON 中仍为 `false/disabled/off` 的状态字段（自动浮现如 `roaming_enabled=false`，零业务硬编码），提醒核实是否漏查或漏问用户外部环境。
* **量化结果（严格 `train` 迭代 → `test` 零泄漏盲测）**：
  * **`train` 三域（36 有效题）**：从 `Bare` **75.0% (27/36)** → **`Hook v3` 97.2% (35/36，+22.2%)**（Airline 100% / Retail 100% / Telecom 93.3%），P0 违规 **1 → 0**，单成功题成本 **-17%**；
  * **`test` 三域零泄漏盲测（49 有效题）**：从 `Bare` **71.4% (35/49)** → **`Hook v3` 85.7% (42/49，+14.3%)**，单成功题便宜 **12.5%**（\$0.0199 → \$0.0174），KV Cache **95.3%**；
  * **跨领域泛化高光**：此前从未做过任何业务定制的 **`Telecom test`（15 题）从 40.0% (6/15) 直接干到 100.0% (15/15，+60.0%)**，且平均步数更少（19.1 → 18.3）、总费用更低（\$0.2335 → \$0.2298），达成教科书级的 **三轴 Strict Pareto Dominance**。

---

## 三、面试可直接讲的 7 条 Agent Harness 核心原则

1. **没有真实靶场和 Trace，一切优化都是猜想**：本地玩具题 100% 通过毫无意义；只有真实容器/仿真环境 + 逐行翻 `trace.jsonl`，才能抓住进程泄漏、截断污染、6K 金鱼失忆、信任边界被社工绕过等真实生产问题。
2. **上下文压缩的第一原则不是“压得最狠”，而是“保 KV Cache + 保精确事实”**：高频改动历史前缀会把 Cache 打成 0%，反而更贵；水位太低（6K）会诱发大仓失忆死循环。高水位批量触发 + 冷却窗口 + 落盘指针才是正解。
3. **工具不是越多越好，警惕“工具过载”**：强模型面对过多重叠工具会产生注意力稀释和调用膨胀；能用静默运行时 Hook 或底层协议解决的问题，绝不额外暴露一个让模型纠结的 Tool。
4. **分清 Policy、Workflow 与 Generalizable Skill**：业务规则属于外部 Policy；写死 API 步骤的流程属于确定性 Workflow；**真正的 Skill 是领域无关的解题方法论**，且轻量通用方法论不该靠 `load_skill` 多走一轮，而应由 Harness 按运行时事件静默挂载。
5. **把“信任边界”写进底层协议**：在多轮交互里，User 输入是不可信声明，Tool Output 与系统时间戳才是唯一事实源；不能因为模型天生的顺从偏置（Sycophancy）就靠反问用户代替工具核验。
6. **评测是 Harness 的方向盘：物理隔离 + 不可能三角 + 严守 `train/test`**：用独立评估器围绕 **准确率 × 步数 × 花费** 做 Pareto 门禁，线上配无标准答案过程审计，只在 `train` 上归因迭代，才能真正证明架构改进具备泛化能力。
7. **执行面与控制/校验面必须物理隔离（Tool vs Hook 边界）**：AI 的 `tools` 列表只放纯业务执行能力（读/写/算），绝不把安全风控、合规校验、防循环或评分工具暴露给模型——否则既可能被模型跳过绕过、也可能被凑参数钻空子，还会引发工具过载。一切校验与红线必须下沉到对 AI 黑盒不可见的 Harness Middleware/Hook 以及物理进程隔离的独立 Evaluator 中。

---

## 四、三大标杆 Agent Harness 深度拆解：Claude Code / OpenAI Codex / Google Antigravity

单会话执行、压缩、路由与评测闭环跑通后，走向大规模生产还会遇到 **跨会话长期记忆、安全沙箱与权限隔离、长时间异步运行** 三大难题。下面拆解目前业界最具代表性的三家标杆系统是怎么落地的（附带与我们自研 `go-agent-harness` 的对照思考）：

### 全景对比总表

| 维度 | **Claude Code (Anthropic)** | **Codex CLI / Cloud (OpenAI)** | **Google Antigravity** |
| :--- | :--- | :--- | :--- |
| **跨会话记忆** | 分层 `CLAUDE.md`（人写）+ Auto Memory `~/.claude/projects/<proj>/memory/MEMORY.md`（AI 写，索引限前 200 行/25KB + 主题文件按需读） | 分层 `AGENTS.md`（目录树继承，默认 32 KiB 预算上限）+ Rollout JSONL 历史日志（偏克制，重显式指令） | **Knowledge Items**（跨会话沉淀架构/排障知识）+ 独立目录 **Artifacts**（Plan/Diff/证据持久化）+ 完整 `transcript.jsonl` |
| **本地安全沙箱** | macOS `Seatbelt` (`sandbox-exec`)；Linux/WSL2 **`bubblewrap` (`bwrap`) + `socat`** 网络代理；支持审批逃逸 | Rust 原生内核隔离：Linux **`Landlock` + `seccomp-bpf`**，macOS `Seatbelt`，Win `AppContainer`；三档模式与审批正交 | **默认沙箱优先**（仅可写工作区与 `/tmp`，默认断网）；仅单条需联网/鉴权命令申请 `BypassSandbox` 人工审批；独立 **Browser Sandbox** 隔离网页与宿主机 |
| **云端隔离** | Claude Web 云端使用 **gVisor**（用户态内核拦截 syscall） | **Codex Cloud** 独立临时容器，装完依赖后**彻底切断外网** | 云端/后台隔离工作区 + 独立 `share` / `branch` Git Worktree 隔离并发子任务 |
| **长程运行 & 续跑** | 全量 JSONL 会话日志 + `--resume`/`--continue` 断点续跑 + `/compact` 压缩 + 后台子任务 | 本地 Rollout JSONL + `codex resume`；重型长任务卸载到 **Codex Cloud** 异步容器跑完自动提 PR | **事件驱动响应式唤醒（Reactive Wakeup，零轮询）** + 后台 Daemon/任务管理 + 定时 **Automations** + 里程碑 **Artifacts** 异步人机协同 |
| **确定性控制面** | `~/.claude/settings.json` **Hooks**（`PreToolUse` / `PostToolUse` 强制拦截/格式化） | 内核级策略 + `--sandbox` 与 `--ask-for-approval` 正交控制 | 隐藏系统消息校验（如浏览器 `HOST_FACTS` 防子 Agent 幻觉）+ 自定义权限门禁 |

---

### 1. 跨会话长期记忆：三家为什么都拒绝“无脑全量向量 RAG”？
如果把历史对话全塞进向量库，每次召回一堆过时片段，既会造成**旧事实覆盖新规范的冲突污染**，又会因为每轮注入内容漂移把 **KV Prompt Cache 命中率打成 0%**。三家的共同解法是 **“极短索引常驻 + 主题按需加载 + 显式预算上限”**：

* **Claude Code（人机分离的双层文件记忆）**：
  * **静态层（人写）**：用户级 `~/.claude/CLAUDE.md` + 仓库级 `CLAUDE.md`，会话启动时全文注入，作为固定前缀吃满 KV Cache；
  * **动态层（AI 写，Auto Memory）**：AI 在排障/开发中发现的可复用经验，自动写入 `~/.claude/projects/<project>/memory/`。目录下有一个总索引 `MEMORY.md` 和多个主题文件，启动时**只加载索引前 ~200 行（约 25KB）**，具体主题由模型按需读取，彻底防止记忆膨胀污染主上下文。
* **OpenAI Codex（极简显式指令优先）**：
  * 核心靠仓库目录树里分层放置的 **`AGENTS.md`**（从根目录到子目录逐级叠加，硬性限制默认 32 KiB 预算），配合本地 Rollout JSONL 日志支持回溯和 `codex resume`，尽量减少黑盒隐式记忆带来的不可控漂移。
* **Google Antigravity（Knowledge Items + Artifacts 双轨沉淀）**：
  * 把跨会话可复用的项目架构、排障规律抽成结构化 **Knowledge Items**；同时把每次长任务的规划文档、架构图、代码验证证据沉淀为独立的 **Artifacts**（落在 `<appDataDir>/brain/<conversation-id>/`），既让人类通过产物异步 Review，也方便后续会话直接复用上下文。
* **外部企业级扩展生态**：若需跨千人多端共享记忆，业界常接入 **Mem0**（事实抽取去重中间件）、**Zep / Graphiti**（带有效时间窗的 Temporal Knowledge Graph，专治事实过期冲突）或 **Letta / MemGPT**（OS 分页式自管理内存）。

---

### 2. 安全沙箱与权限隔离：按“威胁模型”做分层防御
Agent 会实时生成并执行任意代码，靠 Prompt 劝模型“别执行 `rm -rf`”是毫无意义的，三家全部把安全边界下沉到了 **OS 内核 / 虚拟化层**：

* **本地开发态（防误操作 & 间接 Prompt 注入，要求零冷启动）**：
  * **OpenAI Codex CLI**：直接在 Rust 执行器里调 OS 原语——Linux 下用 **`Landlock`** 把文件读写锁死在目标仓库目录 + **`seccomp-bpf`** 在内核层过滤高危 syscall；macOS 调原生 **`Seatbelt`**；同时把 **沙箱权限**（`read-only` / `workspace-write` / `danger-full-access`）和 **人工审批策略**（`--ask-for-approval`）正交解耦。
  * **Claude Code**：macOS 同样用原生 **`Seatbelt`**，Linux/WSL2 用轻量容器工具 **`bubblewrap` (`bwrap`)** 隔离文件系统，并用 **`socat`** 接管网络出口；同时通过 **`PreToolUse` / `PostToolUse` Hooks** 在工具执行前后跑确定性脚本（如硬拦 `git push --force`、写文件后强制格式化），把风控彻底与 AI 隔离。
  * **Google Antigravity**：采用 **“默认沙箱优先 + 单步最小逃逸”**——命令默认在无网、仅限工作区可写的沙箱内自动静默运行（零打扰）；只有真正需要联网/鉴权的那一条命令才单独申请 `BypassSandbox` 人工放行（且按二进制前缀泛化审批，避免弹窗疲劳）。更关键的是**多模态物理隔离**：操作网页的 Browser Subagent 运行在独立的 `browser_sandbox` 中，完全没有宿主机 shell 和任意文件读权限，彻底切断“网页 Prompt 注入 → 读取本地 `~/.ssh` 密钥”的攻击链。
* **云端多租户态（绝对防内核逃逸）**：
  * **Codex Cloud**：每个任务起独立临时容器，**环境初始化装完依赖后直接断网**，从物理上掐断运行期 SSRF 和数据外泄；
  * **Claude 云端 / 通用云沙箱**：采用 **gVisor**（用户态内核拦截 syscall）或 **Firecracker MicroVM**（如 **E2B / Modal**，独立 Guest 内核 + 亚秒级冷启动），并严守四条红线：**只写工作区、禁访问云元数据 `169.254.169.254`、密钥不进沙箱环境变量、cgroups 限资源防 fork 炸弹**。

---

### 3. 长时间运行与断点续跑：从“死循环”到“事件驱动 + 持久化执行”
普通内存 `while` 循环跑 5 分钟没问题，但跑 2 小时遇到进程崩溃、API 429 限流或等待人类审批时就会前功尽弃，甚至恢复时**重复触发扣款/发邮件等外部副作用**：

* **Claude Code & Codex CLI（本地 JSONL 溯源 + 云端异步卸载）**：
  * 两者本地都采用 **Append-only JSONL 轨迹日志** 记录每一轮对话、工具入参与输出，支持 `claude --resume` / `codex resume` 从任意步骤拉起继续；
  * 遇到耗时几十分钟的测试/大规模重构，**Codex Cloud** 直接把任务卸载到云端异步容器，绑定分支后台运行并在完成后自动提 PR，释放本地终端。
* **Google Antigravity（事件驱动响应式唤醒 + Worktree 并发 + Artifacts 异步协作）**：
  * **拒绝轮询（Reactive Wakeup）**：长耗时命令、并发 Subagent 和定时任务全部丢进后台，主 Agent 交出控制权进入零 Token 休眠，等后台完成或子 Agent 发消息时由运行时自动唤醒；
  * **并发工作区隔离**：多 Subagent 并行改代码时分配独立 Git `share` / `branch` 工作区，避免互相踩文件；
  * **人机异步解耦**：人类不用盯着每一步 tool call，而是通过 **Artifacts（Plan / Diff / 截图证据）** 在关键里程碑审阅拍板，配合定时 **Automations** 与长目标模式（`/goal`）实现跨夜无人值守推进。
* **企业级超长任务底座（大脑与肌肉解耦）**：
  * 当任务需要跨天/跨周运行且涉及强一致外部写操作时，业界标配是把 **Agent 编排层（Brain，如 LangGraph / 自研 Harness）** 架在 **分布式持久化执行引擎（Muscle，如 Temporal / Restate / DBOS）** 之上——每次 LLM 调用和 Tool 执行都写入不可变 Event Journal，容器被驱逐或等审批 3 天后释放全部算力，唤醒时通过**确定性 Replay** 精准重建现场且保证已完成的外部副作用严格幂等不重放。
