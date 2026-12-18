package harness

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"go-agent-harness/internal/tools"
)

// BuildReadOnlyRegistry constructs a strictly read-only tool registry for parallel exploration/review sub-agents.
func BuildReadOnlyRegistry(workDir string, cfg Config) *tools.Registry {
	reg := tools.NewRegistry(workDir)
	tools.RegisterReadOnlyTools(reg)
	reg.Use(tools.ValidateArgsMiddleware())
	if cfg.EnableGuardrails {
		reg.Use(tools.LoopBreakerMiddleware(tools.LoopBreakerConfig{
			MaxErrorStreak:   2,
			MaxRepeatSuccess: 3,
			MaxTimeoutStreak: 2,
		}))
	}
	if cfg.EnableCompaction {
		reg.Use(tools.OutputCompactionMiddleware(16384, cfg.SpillDir))
	}
	return reg
}

// newSubagentExecutor creates a thread-safe SubagentExecutor that spawns isolated child Runners,
// enforces recursion depth limits, and rolls up token/cost telemetry into the parent RunSummary.
func newSubagentExecutor(parent *Runner, parentSummary *RunSummary, summaryMu *sync.Mutex, emit func(TraceEvent)) tools.SubagentExecutor {
	return func(ctx context.Context, req tools.SubagentRequest) tools.SubagentResult {
		start := time.Now()
		childModel := resolveSubagentModel(parent.Cfg, req.Model)

		// Bound child budget so one subagent cannot exhaust the parent's entire cost ceiling.
		childMaxCost := 0.12
		if parent.Cfg.MaxCostUSD > 0 {
			summaryMu.Lock()
			rem := parent.Cfg.MaxCostUSD - parentSummary.EstimatedCostUSD
			summaryMu.Unlock()
			if rem <= 0 {
				return tools.SubagentResult{
					ID:         req.ID,
					Role:       req.Role,
					Model:      childModel,
					Mode:       req.Mode,
					StopReason: "parent_budget_exhausted",
					Error:      "parent cost budget already exhausted",
				}
			}
			if rem < childMaxCost {
				childMaxCost = rem
			}
		}

		childCfg := Config{
			Model:            childModel,
			ReasonModel:      parent.Cfg.ReasonModel,
			ModelMode:        "fixed",
			MaxSteps:         req.MaxSteps,
			MaxTokens:        250000,
			MaxCostUSD:       childMaxCost,
			TaskTimeout:      3 * time.Minute,
			StopMode:         "adaptive",
			EnableCompaction: parent.Cfg.EnableCompaction,
			CompactionMode:   parent.Cfg.CompactionMode,
			EnableGuardrails: parent.Cfg.EnableGuardrails,
			EnableVerifyGate: req.Mode == "worker" && parent.Cfg.EnableVerifyGate,
			EnableSubagents:  false, // hard recursion guard: subagents cannot spawn subagents
			SubagentDepth:    parent.Cfg.SubagentDepth + 1,
			SubagentMode:     req.Mode,
			SubagentRole:     req.Role,
			BashTimeout:      parent.Cfg.BashTimeout,
			SpillDir:         parent.Cfg.SpillDir,
		}

		var childReg *tools.Registry
		if req.Mode == "worker" {
			childReg = BuildRegistry(parent.Tools.WorkDir, childCfg, nil)
		} else {
			childReg = BuildReadOnlyRegistry(parent.Tools.WorkDir, childCfg)
		}

		summaryMu.Lock()
		parentStep := parentSummary.Steps
		summaryMu.Unlock()

		emit(TraceEvent{
			Step:  parentStep,
			Event: "subagent_start",
			Model: childModel,
			Tool:  req.ID,
			Note:  fmt.Sprintf("role=%s mode=%s max_steps=%d", req.Role, req.Mode, req.MaxSteps),
		})

		childRunner := &Runner{
			Client: parent.Client,
			Tools:  childReg,
			Cfg:    childCfg,
		}

		// Sub-agent's role & constraints live in its isolated system prompt (subagent_readonly.md / subagent_worker.md);
		// its user message contains ONLY the clean, self-contained subtask brief.
		childPrompt := strings.TrimSpace(req.Prompt)

		childCtx, cancel := context.WithTimeout(ctx, childCfg.TaskTimeout)
		defer cancel()

		childSum, err := childRunner.Run(childCtx, childPrompt)
		durMs := time.Since(start).Milliseconds()

		res := tools.SubagentResult{
			ID:         req.ID,
			Role:       req.Role,
			Model:      childModel,
			Mode:       req.Mode,
			DurationMs: durMs,
		}
		if childSum != nil {
			res.Finished = childSum.Finished
			res.StopReason = childSum.StopReason
			res.Steps = childSum.Steps
			res.Tokens = childSum.TotalTokens
			res.CostUSD = childSum.EstimatedCostUSD
			res.Summary = childSum.FinalSummary
			res.Mutated = req.Mode == "worker" && childSum.Steps > 0

			// Roll up child usage into parent summary thread-safely so total accounting is 100% honest.
			summaryMu.Lock()
			parentSummary.SubagentCalls++
			parentSummary.PromptTokens += childSum.PromptTokens
			parentSummary.CompletionTokens += childSum.CompletionTokens
			parentSummary.TotalTokens += childSum.TotalTokens
			parentSummary.CacheHitTokens += childSum.CacheHitTokens
			parentSummary.CacheMissTokens += childSum.CacheMissTokens
			parentSummary.EstimatedCostUSD += childSum.EstimatedCostUSD
			summaryMu.Unlock()
		}
		if err != nil {
			res.Error = err.Error()
		}

		emit(TraceEvent{
			Step:       parentStep,
			Event:      "subagent_done",
			Model:      childModel,
			Tool:       req.ID,
			DurationMs: durMs,
			Tokens:     res.Tokens,
			IsError:    res.Error != "",
			Note:       fmt.Sprintf("role=%s stop=%s steps=%d cost=$%.4f", req.Role, res.StopReason, res.Steps, res.CostUSD),
		})
		return res
	}
}

func resolveSubagentModel(cfg Config, requested string) string {
	r := strings.TrimSpace(requested)
	switch strings.ToLower(r) {
	case "", "fast", "chat":
		if cfg.Model != "" {
			return cfg.Model
		}
		return "deepseek-chat"
	case "reason", "reasoner", "thinking":
		if cfg.ReasonModel != "" {
			return cfg.ReasonModel
		}
		return "deepseek-reasoner"
	default:
		return r
	}
}
