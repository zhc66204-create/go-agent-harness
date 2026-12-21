package harness

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"go-agent-harness/internal/compaction"
	"go-agent-harness/internal/llm"
	"go-agent-harness/internal/router"
)

//go:embed prompts/system_conversational.md
var systemConversationalPrompt string

// StdioRequest is one NDJSON line received from an external orchestrator (e.g. tau2-bench).
type StdioRequest struct {
	Type         string        `json:"type"` // "init" | "step" | "close"
	DomainPolicy string        `json:"domain_policy,omitempty"`
	Tools        []llm.ToolDef `json:"tools,omitempty"`
	Messages     []llm.Message `json:"messages,omitempty"`
}

// StdioResponse is one NDJSON line emitted back to the external orchestrator.
type StdioResponse struct {
	Type             string         `json:"type"` // "ready" | "assistant" | "closed" | "error"
	Model            string         `json:"model,omitempty"`
	Content          string         `json:"content,omitempty"`
	ToolCalls        []llm.ToolCall `json:"tool_calls,omitempty"`
	PromptTokens     int            `json:"prompt_tokens,omitempty"`
	CompletionTokens int            `json:"completion_tokens,omitempty"`
	CacheHitTokens   int            `json:"cache_hit_tokens,omitempty"`
	CostUSD          float64        `json:"cost_usd,omitempty"`
	Summary          *RunSummary    `json:"summary,omitempty"`
	Error            string         `json:"error,omitempty"`
}

// ServeStdio runs go-agent-harness in External-Tool Conversational Mode over NDJSON stdin/stdout.
// External benchmarks like tau2-bench own the business DB & user simulator, while go-agent-harness
// owns the LLM client, dynamic model routing/hot-swap, prompt isolation, compaction, loop-breaking,
// and exact per-model USD cost accounting.
func (r *Runner) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	start := time.Now()
	scanner := bufio.NewScanner(in)
	// Allow large domain policies / tool schemas (up to 4 MiB per NDJSON line).
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(out)

	var (
		messages    []llm.Message
		toolDefs    []llm.ToolDef
		modRouter   *router.Router
		comp        compaction.Compactor
		summary     = &RunSummary{}
		step        = 0
		lastPrompt  = 0
		repeatCount = make(map[string]int)
		errStreak   = 0
		initialized = false
	)

	var traceFile *os.File
	if r.Cfg.TracePath != "" {
		f, err := os.Create(r.Cfg.TracePath)
		if err == nil {
			defer f.Close()
			traceFile = f
		}
	}
	emit := func(ev TraceEvent) {
		if traceFile == nil {
			return
		}
		ev.Timestamp = time.Now().Format(time.RFC3339)
		b, _ := json.Marshal(ev)
		_, _ = traceFile.Write(append(b, '\n'))
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req StdioRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(StdioResponse{Type: "error", Error: fmt.Sprintf("invalid json: %v", err)})
			continue
		}

		switch req.Type {
		case "init":
			toolDefs = req.Tools
			sysPrompt := strings.TrimSpace(systemConversationalPrompt)
			if strings.TrimSpace(req.DomainPolicy) != "" {
				sysPrompt = fmt.Sprintf("%s\n\n<policy>\n%s\n</policy>", sysPrompt, strings.TrimSpace(req.DomainPolicy))
			}
			messages = []llm.Message{{Role: "system", Content: sysPrompt}}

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
			}, req.DomainPolicy)
			if err != nil {
				_ = enc.Encode(StdioResponse{Type: "error", Error: err.Error()})
				return err
			}
			if r.Cfg.EnableCompaction {
				comp, _ = compaction.NewFromMode(r.Cfg.CompactionMode, r.Client, r.Cfg.SpillDir)
			}
			initialized = true
			emit(TraceEvent{Step: 0, Event: "serve_init", Model: modRouter.CurrentModel(), Note: fmt.Sprintf("tools=%d", len(toolDefs))})
			_ = enc.Encode(StdioResponse{Type: "ready", Model: modRouter.CurrentModel()})

		case "step":
			if !initialized {
				_ = enc.Encode(StdioResponse{Type: "error", Error: "received step before init"})
				continue
			}
			step++
			summary.Steps = step

			// Append incoming user or tool messages from external orchestrator.
			for _, m := range req.Messages {
				if m.Role == "tool" && (strings.Contains(strings.ToLower(m.Content), "error:") || strings.Contains(strings.ToLower(m.Content), "invalid")) {
					errStreak++
				} else if m.Role == "tool" {
					errStreak = 0
				}
				messages = append(messages, m)
			}

			// Auto-escalate to reasoning model if repeated tool errors happen in auto mode.
			if errStreak >= 2 {
				if esc := modRouter.EvaluateEscalation(router.EscalationSignal{
					Step:            step,
					LoopBreakerHits: errStreak,
				}); esc.Switched {
					emit(TraceEvent{Step: step, Event: "model_hot_swap", Model: esc.Model, Note: fmt.Sprintf("%s -> %s (%s)", esc.From, esc.Model, esc.Reason)})
				}
			}

			// Poll live override file before each LLM call.
			if hot := modRouter.CheckHotOverride(step); hot.Switched {
				emit(TraceEvent{Step: step, Event: "model_hot_swap", Model: hot.Model, Note: fmt.Sprintf("%s -> %s (%s)", hot.From, hot.Model, hot.Reason)})
			}
			activeModel := modRouter.CurrentModel()

			// Optional KV-cache-friendly compaction for very long conversations.
			if r.Cfg.EnableCompaction && comp != nil {
				cRes, cErr := comp.Compact(ctx, compaction.Context{
					Step:             step,
					LastPromptTokens: lastPrompt,
					Model:            activeModel,
				}, messages)
				if cErr == nil && cRes.Compacted {
					messages = cRes.Messages
					summary.FoldCount += cRes.MaskedMessages + cRes.DroppedTurns
					emit(TraceEvent{Step: step, Event: "context_compacted", Tokens: lastPrompt, Note: cRes.Note})
				}
			}

			resp, err := r.Client.Chat(ctx, llm.ChatRequest{
				Model:       activeModel,
				Messages:    llm.SanitizeMessagesForModel(activeModel, messages),
				Tools:       toolDefs,
				Temperature: 0,
			})
			if err != nil {
				_ = enc.Encode(StdioResponse{Type: "error", Error: err.Error()})
				continue
			}

			lastPrompt = resp.Usage.PromptTokens
			turnHit := resp.Usage.EffectiveCacheHitTokens()
			turnMiss := resp.Usage.EffectiveCacheMissTokens()
			turnCost := llm.EstimateCostUSD(activeModel, turnHit, turnMiss, resp.Usage.CompletionTokens)
			summary.PromptTokens += resp.Usage.PromptTokens
			summary.CompletionTokens += resp.Usage.CompletionTokens
			summary.TotalTokens += resp.Usage.TotalTokens
			summary.CacheHitTokens += turnHit
			summary.CacheMissTokens += turnMiss
			summary.EstimatedCostUSD += turnCost

			msg := resp.Choices[0].Message

			// Guardrail: detect identical repeated tool call loops and inject a <system-reminder> once.
			if r.Cfg.EnableGuardrails && len(msg.ToolCalls) > 0 {
				repeated := false
				for _, tc := range msg.ToolCalls {
					sig := tc.Function.Name + "\x00" + strings.TrimSpace(tc.Function.Arguments)
					repeatCount[sig]++
					if repeatCount[sig] >= 3 {
						repeated = true
						repeatCount[sig] = 0
					}
				}
				if repeated {
					summary.LoopBreakerHits++
					// Retry once internally with a clear <system-reminder> to stop repeating the same tool call.
					retryMsgs := append(append([]llm.Message(nil), messages...), llm.Message{
						Role:    "user",
						Content: wrapSystemReminder("[HARNESS LOOP BREAKER] You are repeating the exact same tool call with identical arguments. Use the information already retrieved or ask the user for clarification instead of repeating this call."),
					})
					if rResp, rErr := r.Client.Chat(ctx, llm.ChatRequest{
						Model:       activeModel,
						Messages:    llm.SanitizeMessagesForModel(activeModel, retryMsgs),
						Tools:       toolDefs,
						Temperature: 0,
					}); rErr == nil && len(rResp.Choices) > 0 {
						msg = rResp.Choices[0].Message
						rHit := rResp.Usage.EffectiveCacheHitTokens()
						rMiss := rResp.Usage.EffectiveCacheMissTokens()
						rCost := llm.EstimateCostUSD(activeModel, rHit, rMiss, rResp.Usage.CompletionTokens)
						summary.PromptTokens += rResp.Usage.PromptTokens
						summary.CompletionTokens += rResp.Usage.CompletionTokens
						summary.TotalTokens += rResp.Usage.TotalTokens
						summary.CacheHitTokens += rHit
						summary.CacheMissTokens += rMiss
						summary.EstimatedCostUSD += rCost
						turnCost += rCost
					}
				}
			}

			// Enforce tau2 half-duplex invariant: if tool_calls are present, clear content so
			// the orchestrator never rejects a message containing both text and tool_calls.
			if len(msg.ToolCalls) > 0 && strings.TrimSpace(msg.Content) != "" {
				msg.Content = ""
			}

			messages = append(messages, msg)
			emit(TraceEvent{Step: step, Event: "assistant_turn", Model: activeModel, Tokens: resp.Usage.TotalTokens})

			_ = enc.Encode(StdioResponse{
				Type:             "assistant",
				Model:            activeModel,
				Content:          msg.Content,
				ToolCalls:        msg.ToolCalls,
				PromptTokens:     resp.Usage.PromptTokens,
				CompletionTokens: resp.Usage.CompletionTokens,
				CacheHitTokens:   turnHit,
				CostUSD:          turnCost,
			})

		case "close":
			summary.Finished = true
			summary.StopReason = "external_close"
			summary.finalize(modRouter, start)
			_ = enc.Encode(StdioResponse{Type: "closed", Summary: summary})
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return nil
}
