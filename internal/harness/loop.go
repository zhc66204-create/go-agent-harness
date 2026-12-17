package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go-agent-harness/internal/compaction"
	"go-agent-harness/internal/llm"
	"go-agent-harness/internal/tools"
)

type Config struct {
	Model              string
	MaxSteps           int
	MaxTokens          int     // safety fuse max total tokens (default 800000)
	MaxCostUSD         float64 // safety fuse max estimated USD cost per task (default 0.25)
	EnableCompaction   bool
	CompactionMode     string // "hybrid" (default) | "masking" | "rule" | "llm"
	EnableGuardrails   bool
	EnableVerifyGate   bool
	MaxVerifyRejects   int
	FoldAfterStep      int
	FoldTokenThreshold int
	BashTimeout        time.Duration
	SpillDir           string
	TracePath          string
}

type TraceEvent struct {
	Timestamp string `json:"ts"`
	Step      int    `json:"step"`
	Event     string `json:"event"`
	Tool      string `json:"tool,omitempty"`
	Args      string `json:"args,omitempty"`
	ExitCode  int    `json:"exit_code,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Spilled   bool   `json:"spilled,omitempty"`
	Mutated   bool   `json:"mutated,omitempty"`
	BlockedBy string `json:"blocked_by,omitempty"`
	DurationMs int64 `json:"duration_ms,omitempty"`
	Tokens    int    `json:"tokens,omitempty"`
	Note      string `json:"note,omitempty"`
}

type RunSummary struct {
	Finished          bool    `json:"finished"`
	StopReason        string  `json:"stop_reason"`
	Steps             int     `json:"steps"`
	PromptTokens      int     `json:"prompt_tokens"`
	CompletionTokens  int     `json:"completion_tokens"`
	TotalTokens       int     `json:"total_tokens"`
	CacheHitTokens    int     `json:"cache_hit_tokens"`
	CacheMissTokens   int     `json:"cache_miss_tokens"`
	CacheHitRate      float64 `json:"cache_hit_rate"`
	EstimatedCostUSD  float64 `json:"estimated_cost_usd"`
	TruncatedTurns    int     `json:"truncated_turns"`
	LoopBreakerHits   int     `json:"loop_breaker_hits"`
	VerifyGateRejects int     `json:"verify_gate_rejects"`
	SpillCount        int     `json:"spill_count"`
	FoldCount         int     `json:"fold_count"`
	TimeoutCount      int     `json:"timeout_count"`
	DurationMs        int64   `json:"duration_ms"`
	FinalSummary      string  `json:"final_summary"`
}

func (s *RunSummary) finalize(model string, start time.Time) {
	s.DurationMs = time.Since(start).Milliseconds()
	if s.PromptTokens > 0 {
		s.CacheHitRate = float64(s.CacheHitTokens) / float64(s.PromptTokens)
	}
	s.EstimatedCostUSD = llm.EstimateCostUSD(model, s.CacheHitTokens, s.CacheMissTokens, s.CompletionTokens)
}

type Runner struct {
	Client    llm.Client
	Tools     *tools.Registry
	Compactor compaction.Compactor
	Cfg       Config
}

// BuildRegistry declaratively assembles tool groups and middleware layers from Config:
//   - exp0_baseline:   core tools (stateless bash) + [Validate]
//   - exp1_compaction: core tools (stateless bash) + [Validate, OutputCompaction]
//   - exp2_guardrails: persistent bash + fs_read/fs_write + runtime (task_manage, todo_write) + [Validate, LoopBreaker, OutputCompaction]
//   - exp3_full:       all 9 tools + [Validate, LoopBreaker, WorkspaceMutation, OutputCompaction] + VerifyGate
func BuildRegistry(workDir string, cfg Config, onLoopHit func(reason string)) *tools.Registry {
	reg := tools.NewRegistry(workDir)
	var tm *tools.TaskManager
	if cfg.EnableGuardrails {
		tm = tools.NewTaskManager(workDir, "")
	}
	tools.RegisterCoreTools(reg, cfg.BashTimeout, cfg.EnableGuardrails, tm)
	if cfg.EnableGuardrails {
		tools.RegisterStructuredTools(reg)
		tools.RegisterRuntimeTools(reg, tm, tools.NewTodoStore())
	}

	reg.Use(tools.ValidateArgsMiddleware())
	if cfg.EnableGuardrails {
		reg.Use(tools.LoopBreakerMiddleware(tools.LoopBreakerConfig{
			MaxErrorStreak:   2,
			MaxRepeatSuccess: 3,
			MaxTimeoutStreak: 2,
			OnHit:            onLoopHit,
		}))
	}
	if cfg.EnableVerifyGate {
		reg.Use(tools.WorkspaceMutationMiddleware())
	}
	if cfg.EnableCompaction {
		reg.Use(tools.OutputCompactionMiddleware(4096, cfg.SpillDir))
	}
	return reg
}

func (r *Runner) Run(ctx context.Context, task string) (*RunSummary, error) {
	start := time.Now()
	if r.Cfg.MaxSteps <= 0 {
		r.Cfg.MaxSteps = 50
	}
	if r.Cfg.MaxTokens <= 0 {
		r.Cfg.MaxTokens = 800000
	}
	if r.Cfg.MaxCostUSD <= 0 {
		r.Cfg.MaxCostUSD = 0.25
	}
	if r.Cfg.MaxVerifyRejects <= 0 {
		r.Cfg.MaxVerifyRejects = 2
	}
	if r.Cfg.FoldAfterStep <= 0 {
		r.Cfg.FoldAfterStep = 8
	}
	if r.Cfg.FoldTokenThreshold <= 0 {
		r.Cfg.FoldTokenThreshold = 5000
	}

	var traceFile *os.File
	if r.Cfg.TracePath != "" {
		f, err := os.Create(r.Cfg.TracePath)
		if err != nil {
			return nil, fmt.Errorf("create trace file: %w", err)
		}
		defer f.Close()
		traceFile = f
	}
	emit := func(ev TraceEvent) {
		if traceFile == nil {
			return
		}
		ev.Timestamp = time.Now().Format(time.RFC3339)
		b, _ := json.Marshal(ev)
		_, _ = traceFile.Write(append(b, '\n'))
	}

	summary := &RunSummary{}
	if r.Tools == nil {
		r.Tools = BuildRegistry(".", r.Cfg, nil)
	}
	defer r.Tools.Close()
	comp := r.Compactor
	if r.Cfg.EnableCompaction && comp == nil {
		var err error
		comp, err = compaction.NewFromMode(r.Cfg.CompactionMode, r.Client, r.Cfg.SpillDir)
		if err != nil {
			return nil, err
		}
	}

	sysPrompt := buildSystemPrompt(r.Tools.WorkDir, r.Cfg)
	messages := []llm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: task},
	}

	hasPassedVerification := false
	verifyRejects := 0
	lastPromptTokens := 0
	budgetWarned := false
	readOnlyStreak := 0

	for step := 1; step <= r.Cfg.MaxSteps; step++ {
		summary.Steps = step

		// Exp 1: Dedicated pluggable context compaction (masking / rule / llm / hybrid).
		if r.Cfg.EnableCompaction && comp != nil {
			cRes, cErr := comp.Compact(ctx, compaction.Context{
				Step:             step,
				LastPromptTokens: lastPromptTokens,
				Model:            r.Cfg.Model,
			}, messages)
			if cErr == nil && cRes.Compacted {
				messages = cRes.Messages
				// Re-pin active structured TODO checklist after turn-level compaction so requirements are never lost.
				if cRes.DroppedTurns > 0 && r.Tools.TodoStore != nil {
					if todoMD := r.Tools.TodoStore.RenderMarkdown(); todoMD != "" {
						messages = append(messages, llm.Message{
							Role:    "user",
							Content: "[HARNESS PINNED PLAN] Active checklist preserved across compaction:\n" + todoMD,
						})
					}
				}
				summary.FoldCount += cRes.MaskedMessages + cRes.DroppedTurns
				summary.SpillCount += cRes.SpilledFiles
				emit(TraceEvent{
					Step:   step,
					Event:  "context_compacted",
					Tokens: lastPromptTokens,
					Note:   fmt.Sprintf("[%s] %s", cRes.Strategy, cRes.Note),
				})
			}
		}

		// Soft convergence nudge before hitting max_steps.
		if !budgetWarned && r.Cfg.MaxSteps >= 8 && r.Cfg.MaxSteps-step == 3 {
			budgetWarned = true
			messages = append(messages, llm.Message{
				Role:    "user",
				Content: "[HARNESS BUDGET NOTICE] Only 3 steps remain before max_steps. Run your final verification check and call finish.",
			})
			emit(TraceEvent{Step: step, Event: "budget_warning", Note: "3 steps remaining"})
		}

		resp, err := r.Client.Chat(ctx, llm.ChatRequest{
			Model:       r.Cfg.Model,
			Messages:    messages,
			Tools:       r.Tools.Definitions(),
			Temperature: 0,
		})
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
				summary.StopReason = "task_timeout"
			} else {
				summary.StopReason = "llm_error"
			}
			summary.finalize(r.Cfg.Model, start)
			emit(TraceEvent{Step: step, Event: summary.StopReason, Note: err.Error()})
			return summary, err
		}

		lastPromptTokens = resp.Usage.PromptTokens
		summary.PromptTokens += resp.Usage.PromptTokens
		summary.CompletionTokens += resp.Usage.CompletionTokens
		summary.TotalTokens += resp.Usage.TotalTokens
		summary.CacheHitTokens += resp.Usage.EffectiveCacheHitTokens()
		summary.CacheMissTokens += resp.Usage.EffectiveCacheMissTokens()

		choice := resp.Choices[0]
		emit(TraceEvent{Step: step, Event: "assistant_turn", Tokens: resp.Usage.TotalTokens})

		currentCost := llm.EstimateCostUSD(r.Cfg.Model, summary.CacheHitTokens, summary.CacheMissTokens, summary.CompletionTokens)
		if summary.TotalTokens >= r.Cfg.MaxTokens || (r.Cfg.MaxCostUSD > 0 && currentCost >= r.Cfg.MaxCostUSD) {
			summary.StopReason = "token_budget_exceeded"
			summary.finalize(r.Cfg.Model, start)
			emit(TraceEvent{Step: step, Event: "token_budget_exceeded", Tokens: summary.TotalTokens, Note: fmt.Sprintf("cost=$%.4f", currentCost)})
			return summary, nil
		}

		// Guard against finish_reason == "length" (e.g. 8K truncated JSON tool call):
		// NEVER append the truncated garbage assistant message into history, or it poisons
		// the context window with 8K+ broken tokens per turn.
		if choice.FinishReason == "length" {
			summary.TruncatedTurns++
			truncMsg := "[HARNESS OUTPUT TRUNCATED] Your previous response hit the max output token limit and was cut off mid-output. Keep each tool call concise, avoid dumping huge inline scripts/regexes in one turn, or split edits into smaller steps."
			messages = append(messages, llm.Message{
				Role:    "user",
				Content: truncMsg,
			})
			emit(TraceEvent{Step: step, Event: "output_truncated", Tokens: resp.Usage.CompletionTokens, Note: truncMsg})
			continue
		}

		msg := choice.Message
		messages = append(messages, msg)

		if len(msg.ToolCalls) == 0 {
			// Exp 3: Close assistant_stop bypass on Verify-Before-Finish Gate.
			if r.Cfg.EnableVerifyGate && !hasPassedVerification && verifyRejects < r.Cfg.MaxVerifyRejects {
				verifyRejects++
				summary.VerifyGateRejects++
				rejectMsg := "[HARNESS VERIFY GATE] You stopped without running a passing read-only verification command (exit_code=0, no file edits) since your last workspace change. Run a verification check via bash and then call finish."
				messages = append(messages, llm.Message{
					Role:    "user",
					Content: rejectMsg,
				})
				emit(TraceEvent{Step: step, Event: "verify_gate_reject", Tool: "assistant_stop", Note: rejectMsg})
				continue
			}
			summary.Finished = true
			summary.StopReason = "assistant_stop"
			summary.FinalSummary = msg.Content
			summary.finalize(r.Cfg.Model, start)
			return summary, nil
		}

		turnMutated := false
		for _, tc := range msg.ToolCalls {
			name := tc.Function.Name
			args := tc.Function.Arguments

			if name == "finish" {
				// Exp 3: Verify-Before-Finish Gate
				if r.Cfg.EnableVerifyGate && !hasPassedVerification && verifyRejects < r.Cfg.MaxVerifyRejects {
					verifyRejects++
					summary.VerifyGateRejects++
					rejectMsg := "[HARNESS VERIFY GATE] Cannot finish yet: no passing read-only verification command (exit_code=0, no file edits) has been recorded since your last workspace change. Run a test or verification command via bash first."
					messages = append(messages, llm.Message{
						Role:       "tool",
						ToolCallID: tc.ID,
						Name:       name,
						Content:    rejectMsg,
					})
					emit(TraceEvent{Step: step, Event: "verify_gate_reject", Tool: name, Note: rejectMsg})
					continue
				}

				var finishArgs struct {
					Summary string `json:"summary"`
				}
				_ = json.Unmarshal([]byte(args), &finishArgs)
				summary.Finished = true
				summary.StopReason = "finish_tool"
				summary.FinalSummary = finishArgs.Summary
				summary.finalize(r.Cfg.Model, start)
				emit(TraceEvent{Step: step, Event: "finish", Note: finishArgs.Summary})
				return summary, nil
			}

			tStart := time.Now()
			callCtx, res := r.Tools.Execute(ctx, step, name, args)
			durMs := time.Since(tStart).Milliseconds()

			if res.Spilled {
				summary.SpillCount++
			}
			if res.TimedOut {
				summary.TimeoutCount++
			}
			if strings.HasPrefix(res.BlockedBy, "loop_breaker") {
				summary.LoopBreakerHits++
			}

			emit(TraceEvent{
				Step:       step,
				Event:      "tool_exec",
				Tool:       name,
				Args:       args,
				ExitCode:   res.ExitCode,
				IsError:    res.IsError,
				TimedOut:   res.TimedOut,
				Spilled:    res.Spilled,
				Mutated:    res.Mutated,
				BlockedBy:  res.BlockedBy,
				DurationMs: durMs,
			})

			// Update verification state using WorkspaceMutationMiddleware signal.
			if res.Mutated || (callCtx != nil && callCtx.Mutated) {
				hasPassedVerification = false
				turnMutated = true
			} else if name == "bash" && !res.IsError && res.ExitCode == 0 && res.BlockedBy == "" {
				hasPassedVerification = true
			}

			messages = append(messages, llm.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       name,
				Content:    res.Output,
			})
		}

		// Read-Only Stagnation Guard: nudge agent out of analysis paralysis after 6 consecutive non-mutating turns.
		if r.Cfg.EnableGuardrails {
			if turnMutated {
				readOnlyStreak = 0
			} else {
				readOnlyStreak++
				if readOnlyStreak >= 6 {
					readOnlyStreak = 0
					nudge := "[HARNESS PROGRESS NUDGE] You have spent 6 consecutive turns inspecting without modifying any files. Stop re-checking already inspected files, commit to a concrete plan, and start implementing and testing now."
					messages = append(messages, llm.Message{Role: "user", Content: nudge})
					emit(TraceEvent{Step: step, Event: "stagnation_nudge", Note: nudge})
				}
			}
		}
	}

	summary.StopReason = "max_steps_reached"
	summary.finalize(r.Cfg.Model, start)
	emit(TraceEvent{Step: r.Cfg.MaxSteps, Event: "max_steps_reached"})
	return summary, nil
}
