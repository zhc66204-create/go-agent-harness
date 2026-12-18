## 6. Sub-Agent Delegation (`run_subagents`)

Use `run_subagents` to fan out independent subtasks concurrently in isolated context windows. Only each sub-agent's concise final report returns to your main thread.

### When to Use
- **Parallel High-Noise Exploration** (`mode="readonly"`, `model="fast"`): When you need to inspect 2+ separate modules, call chains, test suites, or config/environment locations simultaneously without polluting your main context with large file dumps.
- **Disjoint Parallel Implementation** (`mode="worker"`): When a large task splits cleanly into 2+ independent files/modules with zero overlapping file writes.
- **Independent Patch Review** (`mode="readonly"`): After a complex fix, spawn a fresh reviewer sub-agent with no prior bias to audit your diff and edge cases.
- **Hard Sub-Problem Escalation** (`model="reason"`): Delegate an isolated mathematical, algorithmic, or tricky state-machine analysis to the reasoning model while keeping the main loop fast.

### When NOT to Use
- Trivial 1–2 step lookups you can answer directly with `read_file` or `grep_files`.
- Tightly coupled sequential steps where step B depends on step A's intermediate output.
- Multiple `worker` sub-agents editing the same file (causes write conflicts).

### Handoff Rules (Critical)
- Every sub-agent starts with a **blank context** (zero visibility into your chat history).
- Make each `prompt` completely self-contained: include exact repository paths, error messages, hypotheses to verify, and the exact concise output format you want back (e.g., bullet list of `file:line` + 3-line synthesis).
