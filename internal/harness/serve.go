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
	"go-agent-harness/internal/service"
	"go-agent-harness/internal/skills"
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
// owns the LLM client, dynamic model routing/hot-swap, progressive-disclosure domain skills,
// deterministic local service tools, session entity ledger, pre-write policy gate, compaction,
// loop-breaking, and exact per-model USD cost accounting.
func (r *Runner) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	start := time.Now()
	scanner := bufio.NewScanner(in)
	// Allow large domain policies / tool schemas (up to 4 MiB per NDJSON line).
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(out)

	var (
		messages         []llm.Message
		toolDefs         []llm.ToolDef
		modRouter        *router.Router
		comp             compaction.Compactor
		ledger           *service.Ledger
		skillHooks       *skills.HookEngine
		toolCallIDToName = make(map[string]string)
		summary          = &RunSummary{}
		step             = 0
		lastPrompt       = 0
		repeatCount      = make(map[string]int)
		errStreak        = 0
		initialized      = false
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
			toolDefs = append([]llm.ToolDef(nil), req.Tools...)
			var sysBuilder strings.Builder
			sysBuilder.WriteString(strings.TrimSpace(systemConversationalPrompt))
			if strings.TrimSpace(req.DomainPolicy) != "" {
				fmt.Fprintf(&sysBuilder, "\n\n<policy>\n%s\n</policy>", strings.TrimSpace(req.DomainPolicy))
			}

			// Determine skill mode: "hooks" (event-driven domain-agnostic runtime hooks, 0 local tools),
			// "domain" (legacy domain skills + local tools), or "none" (bare).
			skillMode := strings.ToLower(strings.TrimSpace(r.Cfg.SkillMode))
			if skillMode == "" {
				if r.Cfg.EnableSkills {
					skillMode = "domain"
				} else {
					skillMode = "none"
				}
			}

			switch skillMode {
			case "hooks":
				skillHooks = skills.NewHookEngine(toolDefs)
			case "domain":
				// Progressive-disclosure Domain Skills + Dynamic Local Tool Binding + Entity Ledger
				if skillReg, sErr := skills.NewRegistry(r.Cfg.SkillsDir); sErr == nil {
					if idx := skillReg.RenderIndex(); idx != "" {
						fmt.Fprintf(&sysBuilder, "\n\n%s", idx)
					}
					if matched := skillReg.Match(req.DomainPolicy); matched != nil {
						domain := ""
						if strings.Contains(matched.Name, "airline") {
							domain = "airline"
						} else if strings.Contains(matched.Name, "retail") {
							domain = "retail"
						}
						ledger = service.NewLedger(domain)
						fmt.Fprintf(&sysBuilder, "\n\n<active-skill name=%q>\n%s\n</active-skill>", matched.Name, matched.Body)
						// Dynamically bind this skill's deterministic local Go tools.
						localDefs := service.LocalToolDefinitions(matched.Tools)
						toolDefs = append(toolDefs, localDefs...)
						summary.SkillsLoaded = append(summary.SkillsLoaded, matched.Name)
						emit(TraceEvent{
							Step:  0,
							Event: "skill_loaded",
							Tool:  matched.Name,
							Note:  fmt.Sprintf("trigger=auto_match domain=%s bound_tools=%d", domain, len(localDefs)),
						})
					}
				}
			}

			messages = []llm.Message{{Role: "system", Content: sysBuilder.String()}}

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
			emit(TraceEvent{Step: 0, Event: "serve_init", Model: modRouter.CurrentModel(), Note: fmt.Sprintf("tools=%d skills=%v", len(toolDefs), summary.SkillsLoaded)})
			_ = enc.Encode(StdioResponse{Type: "ready", Model: modRouter.CurrentModel()})

		case "step":
			if !initialized {
				_ = enc.Encode(StdioResponse{Type: "error", Error: "received step before init"})
				continue
			}
			step++
			summary.Steps = step

			// Append incoming user or tool messages from external orchestrator & feed Session Entity Ledger
			// or Event-Driven Runtime Skill Hooks (zero extra tools, zero extra turns).
			for _, m := range req.Messages {
				if m.Role == "user" && skillHooks != nil {
					if inj := skillHooks.OnUserMessage(m.Content); inj != nil {
						m.Content = strings.TrimSpace(m.Content) + "\n\n" + wrapSystemReminder(inj.Body)
						summary.SkillsLoaded = append(summary.SkillsLoaded, inj.Name)
						emit(TraceEvent{
							Step:  step,
							Event: "skill_hook_injected",
							Tool:  inj.Name,
							Note:  inj.Reason,
						})
					}
				}
				if m.Role == "tool" {
					tName := m.Name
					if tName == "" {
						tName = toolCallIDToName[m.ToolCallID]
					}
					if ledger != nil && tName != "" {
						ledger.IngestToolOutput(tName, m.Content)
					}
					if skillHooks != nil {
						if inj := skillHooks.OnToolOutput(tName, m.Content); inj != nil {
							m.Content = strings.TrimSpace(m.Content) + "\n\n" + wrapSystemReminder(inj.Body)
							summary.SkillsLoaded = append(summary.SkillsLoaded, inj.Name)
							emit(TraceEvent{
								Step:  step,
								Event: "skill_hook_injected",
								Tool:  inj.Name,
								Note:  inj.Reason,
							})
						}
					}
					if strings.Contains(strings.ToLower(m.Content), "error:") || strings.Contains(strings.ToLower(m.Content), "invalid") {
						errStreak++
					} else {
						errStreak = 0
					}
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

			// Optional KV-cache-friendly compaction for very long conversations.
			if r.Cfg.EnableCompaction && comp != nil {
				cRes, cErr := comp.Compact(ctx, compaction.Context{
					Step:             step,
					LastPromptTokens: lastPrompt,
					Model:            modRouter.CurrentModel(),
				}, messages)
				if cErr == nil && cRes.Compacted {
					messages = cRes.Messages
					summary.FoldCount += cRes.MaskedMessages + cRes.DroppedTurns
					emit(TraceEvent{Step: step, Event: "context_compacted", Tokens: lastPrompt, Note: cRes.Note})
				}
			}

			var (
				stepPromptTokens     int
				stepCompletionTokens int
				stepCacheHitTokens   int
				stepCostUSD          float64
				finalMsg             llm.Message
				finalModel           string
				stepErr              error
			)

			// Internal loop handles deterministic local tools (policy_check_action, calc_service_math,
			// service_checklist) and pre-write policy gate retries in-process before returning to tau2.
			for localIter := 0; localIter < 6; localIter++ {
				activeModel := modRouter.CurrentModel()
				finalModel = activeModel

				resp, err := r.Client.Chat(ctx, llm.ChatRequest{
					Model:       activeModel,
					Messages:    llm.SanitizeMessagesForModel(activeModel, messages),
					Tools:       toolDefs,
					Temperature: 0,
				})
				if err != nil {
					stepErr = err
					break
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

				stepPromptTokens += resp.Usage.PromptTokens
				stepCompletionTokens += resp.Usage.CompletionTokens
				stepCacheHitTokens += turnHit
				stepCostUSD += turnCost

				msg := resp.Choices[0].Message

				// 1. If all tool calls are local deterministic Go tools, execute in-process (<1ms) and continue.
				if ledger != nil && len(msg.ToolCalls) > 0 && allLocalTools(msg.ToolCalls) {
					messages = append(messages, msg)
					for _, tc := range msg.ToolCalls {
						outStr, _ := service.ExecuteLocalTool(ledger, tc.Function.Name, tc.Function.Arguments)
						summary.LocalToolCalls++
						emit(TraceEvent{
							Step:  step,
							Event: "local_tool_exec",
							Model: activeModel,
							Tool:  tc.Function.Name,
							Args:  tc.Function.Arguments,
							Note:  outStr,
						})
						messages = append(messages, llm.Message{
							Role:       "tool",
							ToolCallID: tc.ID,
							Name:       tc.Function.Name,
							Content:    outStr,
						})
					}
					continue
				}

				// 2. Pre-Write Policy Gate: intercept hard policy violations / premature transfers before tau2.
				if ledger != nil && len(msg.ToolCalls) > 0 {
					if verdict := service.CheckExternalToolCalls(ledger, msg.ToolCalls); verdict.Blocked {
						summary.PreflightBlocks++
						emit(TraceEvent{
							Step:      step,
							Event:     "preflight_blocked",
							Model:     activeModel,
							BlockedBy: verdict.Reason,
							Note:      verdict.Message,
						})
						// Escalate to reasoning model if in auto mode so the model re-evaluates carefully.
						if esc := modRouter.EvaluateEscalation(router.EscalationSignal{
							Step:             step,
							StagnationNudged: true,
						}); esc.Switched {
							emit(TraceEvent{Step: step, Event: "model_hot_swap", Model: esc.Model, Note: fmt.Sprintf("%s -> %s (preflight:%s)", esc.From, esc.Model, verdict.Reason)})
						}
						messages = append(messages, llm.Message{
							Role:    "user",
							Content: wrapSystemReminder(verdict.Message),
						})
						continue
					}
				}

				// 2b. Event-driven Pre-Escalation Audit (hooks mode only, fires at most once before transfer).
				if skillHooks != nil && len(msg.ToolCalls) > 0 {
					if inj := skillHooks.OnBeforeToolCalls(msg.ToolCalls); inj != nil {
						summary.SkillsLoaded = append(summary.SkillsLoaded, inj.Name)
						emit(TraceEvent{
							Step:  step,
							Event: "skill_hook_intercept",
							Model: activeModel,
							Tool:  inj.Name,
							Note:  inj.Reason,
						})
						messages = append(messages, llm.Message{
							Role:    "user",
							Content: wrapSystemReminder(inj.Body),
						})
						continue
					}
				}

				// 3. Guardrail: detect identical repeated external tool call loops and nudge once.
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
						messages = append(messages, llm.Message{
							Role:    "user",
							Content: wrapSystemReminder("[HARNESS LOOP BREAKER] You are repeating the exact same tool call with identical arguments. Use the information already retrieved or ask the user for clarification instead of repeating this call."),
						})
						continue
					}
				}

				// Enforce tau2 half-duplex invariant: if tool_calls are present, clear content.
				if len(msg.ToolCalls) > 0 && strings.TrimSpace(msg.Content) != "" {
					msg.Content = ""
				}
				for _, tc := range msg.ToolCalls {
					toolCallIDToName[tc.ID] = tc.Function.Name
				}
				if skillHooks != nil && len(msg.ToolCalls) > 0 {
					skillHooks.RecordToolCalls(msg.ToolCalls)
				}
				messages = append(messages, msg)
				finalMsg = msg
				emit(TraceEvent{Step: step, Event: "assistant_turn", Model: activeModel, Tokens: resp.Usage.TotalTokens})
				break
			}

			if stepErr != nil {
				_ = enc.Encode(StdioResponse{Type: "error", Error: stepErr.Error()})
				continue
			}

			_ = enc.Encode(StdioResponse{
				Type:             "assistant",
				Model:            finalModel,
				Content:          finalMsg.Content,
				ToolCalls:        finalMsg.ToolCalls,
				PromptTokens:     stepPromptTokens,
				CompletionTokens: stepCompletionTokens,
				CacheHitTokens:   stepCacheHitTokens,
				CostUSD:          stepCostUSD,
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

func allLocalTools(calls []llm.ToolCall) bool {
	for _, tc := range calls {
		if !service.LocalToolNames[tc.Function.Name] {
			return false
		}
	}
	return len(calls) > 0
}
