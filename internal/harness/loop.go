package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"go-agent-harness/internal/compaction"
	"go-agent-harness/internal/llm"
	"go-agent-harness/internal/router"
	"go-agent-harness/internal/termination"
	"go-agent-harness/internal/tools"
)

type Config struct {
	Model                  string
	ReasonModel            string        // reasoning model for auto-routing / hot-swap (default "deepseek-reasoner")
	ModelMode              string        // "fixed" | "always-reason" | "auto" (empty defaults to "fixed" in unit tests; CLI defaults to "auto")
	ModelOverrideFile      string        // optional live hot-swap override file polled before each step
	MaxSteps               int
	MaxTokens              int           // safety fuse max total tokens (default 800000)
	MaxCostUSD             float64       // safety fuse max estimated USD cost per task (default 0.25)
	TaskTimeout            time.Duration // wall-clock budget passed to termination convergence ramp
	StopMode               string        // "adaptive" (default) | "budget" | "fixed"
	EnableCompaction       bool
	CompactionMode         string // "hybrid" (default) | "masking" | "rule" | "llm"
	EnableGuardrails       bool
	EnableVerifyGate       bool
	EnableSkills           bool   // enable progressive-disclosure domain skills & bound deterministic local tools
	SkillMode              string // "none" (default) | "hooks" (event-driven domain-agnostic meta-skills) | "domain" (legacy domain skills + local tools)
	SkillsDir              string // optional external skills directory for hot-override
	EnableSubagents        bool   // enable concurrent run_subagents fan-out tool (depth 0 only)
	MaxSubagentConcurrency int    // max concurrent sub-agents per batch (default 4)
	SubagentDepth          int    // internal recursion depth counter (0 = root agent)
	SubagentMode           string // internal: "readonly" | "worker" (when SubagentDepth > 0)
	SubagentRole           string // internal: role title placed in sub-agent system prompt
	MaxVerifyRejects       int
	FoldAfterStep          int
	FoldTokenThreshold     int
	BashTimeout            time.Duration
	SpillDir               string
	TracePath              string
}

type TraceEvent struct {
	Timestamp  string `json:"ts"`
	Step       int    `json:"step"`
	Event      string `json:"event"`
	Model      string `json:"model,omitempty"`
	Tool       string `json:"tool,omitempty"`
	Args       string `json:"args,omitempty"`
	ExitCode   int    `json:"exit_code,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	Spilled    bool   `json:"spilled,omitempty"`
	Mutated    bool   `json:"mutated,omitempty"`
	BlockedBy  string `json:"blocked_by,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	Tokens     int    `json:"tokens,omitempty"`
	Note       string `json:"note,omitempty"`
}

type RunSummary struct {
	Finished          bool                 `json:"finished"`
	StopReason        string               `json:"stop_reason"`
	ActiveModel       string               `json:"active_model,omitempty"`
	ModelSwitches     []router.SwitchEvent `json:"model_switches,omitempty"`
	Steps             int                  `json:"steps"`
	PromptTokens      int                  `json:"prompt_tokens"`
	CompletionTokens  int                  `json:"completion_tokens"`
	TotalTokens       int                  `json:"total_tokens"`
	CacheHitTokens    int                  `json:"cache_hit_tokens"`
	CacheMissTokens   int                  `json:"cache_miss_tokens"`
	CacheHitRate      float64              `json:"cache_hit_rate"`
	EstimatedCostUSD  float64              `json:"estimated_cost_usd"`
	TruncatedTurns    int                  `json:"truncated_turns"`
	LoopBreakerHits   int                  `json:"loop_breaker_hits"`
	VerifyGateRejects int                  `json:"verify_gate_rejects"`
	SpillCount        int                  `json:"spill_count"`
	FoldCount         int                  `json:"fold_count"`
	TimeoutCount      int                  `json:"timeout_count"`
	SubagentCalls     int                  `json:"subagent_calls,omitempty"`
	SkillsLoaded      []string             `json:"skills_loaded,omitempty"`
	LocalToolCalls    int                  `json:"local_tool_calls,omitempty"`
	PreflightBlocks   int                  `json:"preflight_blocks,omitempty"`
	DurationMs        int64                `json:"duration_ms"`
	FinalSummary      string               `json:"final_summary"`
}

func (s *RunSummary) finalize(modRouter *router.Router, start time.Time) {
	s.DurationMs = time.Since(start).Milliseconds()
	if s.PromptTokens > 0 {
		s.CacheHitRate = float64(s.CacheHitTokens) / float64(s.PromptTokens)
	}
	if modRouter != nil {
		s.ActiveModel = modRouter.CurrentModel()
		s.ModelSwitches = modRouter.Switches()
	}
}

type Runner struct {
	Client    llm.Client
	Tools     *tools.Registry
	Compactor compaction.Compactor
	Stopper   termination.Stopper
	Router    *router.Router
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
		reg.Use(tools.OutputCompactionMiddleware(16384, cfg.SpillDir))
	}
	return reg
}

func (r *Runner) Run(ctx context.Context, task string) (*RunSummary, error) {
	start := time.Now()
	if r.Cfg.MaxSteps <= 0 {
		r.Cfg.MaxSteps = 100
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
	var traceMu sync.Mutex
	emit := func(ev TraceEvent) {
		if traceFile == nil {
			return
		}
		ev.Timestamp = time.Now().Format(time.RFC3339)
		b, _ := json.Marshal(ev)
		traceMu.Lock()
		_, _ = traceFile.Write(append(b, '\n'))
		traceMu.Unlock()
	}

	summary := &RunSummary{}
	var summaryMu sync.Mutex
	if r.Tools == nil {
		r.Tools = BuildRegistry(".", r.Cfg, nil)
	}
	defer r.Tools.Close()
	if r.Cfg.EnableSubagents && r.Cfg.SubagentDepth == 0 {
		tools.RegisterSubagentTool(
			r.Tools,
			newSubagentExecutor(r, summary, &summaryMu, emit),
			r.Cfg.MaxSubagentConcurrency,
		)
	}
	comp := r.Compactor
	if r.Cfg.EnableCompaction && comp == nil {
		var err error
		comp, err = compaction.NewFromMode(r.Cfg.CompactionMode, r.Client, r.Cfg.SpillDir)
		if err != nil {
			return nil, err
		}
	}
	stopper := r.Stopper
	if stopper == nil {
		mode := r.Cfg.StopMode
		if mode == "" && !r.Cfg.EnableGuardrails {
			mode = "budget"
		}
		var err error
		stopper, err = termination.NewFromMode(mode, termination.Config{
			MaxSteps:    r.Cfg.MaxSteps,
			MaxTokens:   r.Cfg.MaxTokens,
			MaxCostUSD:  r.Cfg.MaxCostUSD,
			MaxDuration: r.Cfg.TaskTimeout,
		})
		if err != nil {
			return nil, err
		}
	}

	modRouter := r.Router
	if modRouter == nil {
		mMode := router.Mode(r.Cfg.ModelMode)
		if mMode == "" {
			mMode = router.ModeFixed
		}
		var err error
		modRouter, err = router.New(router.Config{
			Mode:            mMode,
			FastModel:       r.Cfg.Model,
			ReasonModel:     r.Cfg.ReasonModel,
			OverrideFile:    r.Cfg.ModelOverrideFile,
			EscalateOnNudge: true,
		}, task)
		if err != nil {
			return nil, err
		}
	}
	if sw := modRouter.Switches(); len(sw) > 0 {
		emit(TraceEvent{Step: 0, Event: "model_route", Model: sw[0].To, Note: sw[0].Reason})
	}

	sysPrompt := buildSystemPrompt(r.Cfg)
	userPrompt := buildInitialUserPrompt(r.Tools.WorkDir, task, r.Cfg)
	messages := []llm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userPrompt},
	}

	hasPassedVerification := false
	verifyRejects := 0
	lastPromptTokens := 0
	seenCalls := make(map[string]bool)

	for step := 1; step <= r.Cfg.MaxSteps; step++ {
		summary.Steps = step

		// Live hot-swap check (external override file polled every step).
		if hot := modRouter.CheckHotOverride(step); hot.Switched {
			emit(TraceEvent{
				Step:  step,
				Event: "model_hot_swap",
				Model: hot.Model,
				Note:  fmt.Sprintf("%s -> %s (%s)", hot.From, hot.Model, hot.Reason),
			})
		}
		activeModel := modRouter.CurrentModel()

		// Exp 1: Dedicated pluggable context compaction (masking / rule / llm / hybrid).
		if r.Cfg.EnableCompaction && comp != nil {
			cRes, cErr := comp.Compact(ctx, compaction.Context{
				Step:             step,
				LastPromptTokens: lastPromptTokens,
				Model:            activeModel,
			}, messages)
			if cErr == nil && cRes.Compacted {
				messages = cRes.Messages
				// Re-pin active structured TODO checklist after turn-level compaction so requirements are never lost.
				if cRes.DroppedTurns > 0 && r.Tools.TodoStore != nil {
					if todoMD := r.Tools.TodoStore.RenderMarkdown(); todoMD != "" {
						messages = append(messages, llm.Message{
							Role:    "user",
							Content: wrapSystemReminder("[HARNESS PINNED PLAN] Active checklist preserved across compaction:\n" + todoMD),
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

		resp, err := r.Client.Chat(ctx, llm.ChatRequest{
			Model:       activeModel,
			Messages:    llm.SanitizeMessagesForModel(activeModel, messages),
			Tools:       r.Tools.Definitions(),
			Temperature: 0,
		})
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
				summary.StopReason = "task_timeout"
			} else {
				summary.StopReason = "llm_error"
			}
			summary.finalize(modRouter, start)
			emit(TraceEvent{Step: step, Event: summary.StopReason, Model: activeModel, Note: err.Error()})
			return summary, err
		}

		lastPromptTokens = resp.Usage.PromptTokens
		turnHit := resp.Usage.EffectiveCacheHitTokens()
		turnMiss := resp.Usage.EffectiveCacheMissTokens()
		summary.PromptTokens += resp.Usage.PromptTokens
		summary.CompletionTokens += resp.Usage.CompletionTokens
		summary.TotalTokens += resp.Usage.TotalTokens
		summary.CacheHitTokens += turnHit
		summary.CacheMissTokens += turnMiss
		summary.EstimatedCostUSD += llm.EstimateCostUSD(activeModel, turnHit, turnMiss, resp.Usage.CompletionTokens)

		choice := resp.Choices[0]
		emit(TraceEvent{Step: step, Event: "assistant_turn", Model: activeModel, Tokens: resp.Usage.TotalTokens})

		if summary.TotalTokens >= r.Cfg.MaxTokens || (r.Cfg.MaxCostUSD > 0 && summary.EstimatedCostUSD >= r.Cfg.MaxCostUSD) {
			summary.StopReason = "token_budget_exceeded"
			summary.finalize(modRouter, start)
			emit(TraceEvent{Step: step, Event: "token_budget_exceeded", Model: activeModel, Tokens: summary.TotalTokens, Note: fmt.Sprintf("cost=$%.4f", summary.EstimatedCostUSD)})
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
				Content: wrapSystemReminder(truncMsg),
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
					Content: wrapSystemReminder(rejectMsg),
				})
				emit(TraceEvent{Step: step, Event: "verify_gate_reject", Tool: "assistant_stop", Note: rejectMsg})
				continue
			}
			summary.Finished = true
			summary.StopReason = "assistant_stop"
			summary.FinalSummary = msg.Content
			summary.finalize(modRouter, start)
			return summary, nil
		}

		turnMutated := false
		turnHadError := false
		turnLoopBlocked := false
		turnNovelAction := false
		for _, tc := range msg.ToolCalls {
			name := tc.Function.Name
			args := tc.Function.Arguments
			callKey := name + "\x00" + strings.TrimSpace(args)
			if !seenCalls[callKey] {
				seenCalls[callKey] = true
				turnNovelAction = true
			}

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
				summary.finalize(modRouter, start)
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
				turnLoopBlocked = true
			}
			if res.IsError {
				turnHadError = true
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

		// Evaluate pluggable TerminationController (fixed | budget | adaptive).
		dec := stopper.Evaluate(termination.TurnSignal{
			Step:             step,
			TotalTokens:      summary.TotalTokens,
			EstimatedCostUSD: summary.EstimatedCostUSD,
			Elapsed:          time.Since(start),
			TurnMutated:      turnMutated,
			HadError:         turnHadError,
			LoopBlocked:      turnLoopBlocked,
			NovelAction:      turnNovelAction,
		})
		stagnationNudged := false
		switch dec.Kind {
		case termination.Stop:
			summary.StopReason = dec.Reason
			summary.finalize(modRouter, start)
			emit(TraceEvent{Step: step, Event: dec.Reason, Model: activeModel, Tokens: summary.TotalTokens, Note: dec.Note})
			return summary, nil
		case termination.Nudge:
			messages = append(messages, llm.Message{Role: "user", Content: wrapSystemReminder(dec.Note)})
			emit(TraceEvent{Step: step, Event: dec.Reason, Model: activeModel, Note: dec.Note})
			if dec.Reason == "stagnation_nudge" {
				stagnationNudged = true
			}
		}

		// Automatic mid-run hot-swap escalation to reasoning model when stuck/thrashing.
		if esc := modRouter.EvaluateEscalation(router.EscalationSignal{
			Step:              step,
			StagnationNudged:  stagnationNudged,
			LoopBreakerHits:   summary.LoopBreakerHits,
			VerifyGateRejects: summary.VerifyGateRejects,
		}); esc.Switched {
			emit(TraceEvent{
				Step:  step,
				Event: "model_hot_swap",
				Model: esc.Model,
				Note:  fmt.Sprintf("%s -> %s (%s)", esc.From, esc.Model, esc.Reason),
			})
		}
	}

	summary.StopReason = "max_steps_reached"
	summary.finalize(modRouter, start)
	emit(TraceEvent{Step: r.Cfg.MaxSteps, Event: "max_steps_reached"})
	return summary, nil
}
