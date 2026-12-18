package compaction

import (
	"context"
	"fmt"
	"strings"

	"go-agent-harness/internal/llm"
)

// Context provides runtime telemetry to compaction strategies so they can decide when to trigger.
type Context struct {
	Step             int
	LastPromptTokens int
	Model            string
}

// Result reports the transformed message slice and metrics for tracing/ablation.
type Result struct {
	Messages       []llm.Message
	Compacted      bool
	Strategy       string // "observation_masking" | "rule_checkpoint" | "llm_summary"
	MaskedMessages int
	DroppedTurns   int
	SpilledFiles   int
	Note           string
}

// Compactor is the pluggable context-compaction interface.
type Compactor interface {
	Name() string
	Compact(ctx context.Context, cctx Context, messages []llm.Message) (Result, error)
}

// Turn represents an atomic conversation turn so compaction NEVER splits
// an assistant message with tool_calls from its corresponding role="tool" responses.
type Turn struct {
	Messages []llm.Message
}

// splitHeaderAndTurns separates the immutable prefix ([system, initial_user_task])
// from the sequence of atomic turns that follow.
func splitHeaderAndTurns(messages []llm.Message) (header []llm.Message, turns []Turn) {
	if len(messages) <= 2 {
		return append([]llm.Message(nil), messages...), nil
	}
	header = append([]llm.Message(nil), messages[:2]...)
	i := 2
	for i < len(messages) {
		msg := messages[i]
		if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
			end := i + 1
			for end < len(messages) && messages[end].Role == "tool" {
				end++
			}
			turns = append(turns, Turn{Messages: append([]llm.Message(nil), messages[i:end]...)})
			i = end
			continue
		}
		turns = append(turns, Turn{Messages: []llm.Message{msg}})
		i++
	}
	return header, turns
}

func flattenTurns(header []llm.Message, middle []llm.Message, tail []Turn) []llm.Message {
	out := make([]llm.Message, 0, len(header)+len(middle)+len(tail)*2)
	out = append(out, header...)
	out = append(out, middle...)
	for _, t := range tail {
		out = append(out, t.Messages...)
	}
	return out
}

// HybridCompactor implements two-stage KV-cache-friendly compaction:
//   - Stage 1 (soft watermark): ObservationMasking with disk spill cache (zero LLM cost).
//   - Stage 2 (hard watermark): LLMSummary (with automatic fallback to RuleCheckpoint).
// Both stages use amortized batching so the prompt prefix stays stable between compactions.
type HybridCompactor struct {
	Masker      *ObservationMaskingCompactor
	Summarizer  Compactor // typically LLMSummaryCompactor (falls back to RuleCheckpointCompactor)
	HardTokens  int       // prompt token watermark for Stage 2 full turn compaction (default 16000)
	HardTurns   int       // turn count watermark for Stage 2 full turn compaction (default 18)
	KeepRecent  int       // recent atomic turns preserved verbatim in Stage 2 (default 5)
	minCooldown int
	lastStage2  int
}

func NewHybridCompactor(client llm.Client, spillDir string) *HybridCompactor {
	ruleFallback := &RuleCheckpointCompactor{
		TriggerTokens: 64000,
		TriggerTurns:  45,
		KeepRecent:    10,
	}
	var stage2 Compactor = ruleFallback
	if client != nil {
		stage2 = &LLMSummaryCompactor{
			Client:        client,
			Fallback:      ruleFallback,
			TriggerTokens: 64000,
			TriggerTurns:  45,
			KeepRecent:    10,
		}
	}
	return &HybridCompactor{
		Masker: &ObservationMaskingCompactor{
			SpillDir:      spillDir,
			TriggerTokens: 32000,
			TriggerTurns:  24,
			KeepRecent:    10,
			MinBytes:      512,
		},
		Summarizer:  stage2,
		HardTokens:  64000,
		HardTurns:   45,
		KeepRecent:  10,
		minCooldown: 8,
	}
}

func (h *HybridCompactor) Name() string { return "hybrid" }

func (h *HybridCompactor) Compact(ctx context.Context, cctx Context, messages []llm.Message) (Result, error) {
	_, turns := splitHeaderAndTurns(messages)
	hardTokens := h.HardTokens
	if hardTokens <= 0 {
		hardTokens = 16000
	}
	hardTurns := h.HardTurns
	if hardTurns <= 0 {
		hardTurns = 18
	}

	// Stage 2: Full turn-level checkpoint compaction when hitting hard watermark (with cooldown for KV cache).
	hitHard := (cctx.LastPromptTokens >= hardTokens || len(turns) >= hardTurns) &&
		len(turns) > h.KeepRecent+2 &&
		(h.lastStage2 == 0 || cctx.Step-h.lastStage2 >= h.minCooldown)

	if hitHard && h.Summarizer != nil {
		res, err := h.Summarizer.Compact(ctx, cctx, messages)
		if err == nil && res.Compacted {
			h.lastStage2 = cctx.Step
			return res, nil
		}
	}

	// Stage 1: Lightweight observation masking with disk spill cache.
	if h.Masker != nil {
		return h.Masker.Compact(ctx, cctx, messages)
	}
	return Result{Messages: messages}, nil
}

// NewFromMode builds a Compactor from CLI flag ("hybrid" | "masking" | "rule" | "llm").
func NewFromMode(mode string, client llm.Client, spillDir string) (Compactor, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "hybrid":
		return NewHybridCompactor(client, spillDir), nil
	case "masking":
		return &ObservationMaskingCompactor{
			SpillDir:      spillDir,
			TriggerTokens: 6000,
			TriggerTurns:  8,
			KeepRecent:    4,
			MinBytes:      120,
		}, nil
	case "rule":
		return &RuleCheckpointCompactor{
			TriggerTokens: 10000,
			TriggerTurns:  12,
			KeepRecent:    5,
		}, nil
	case "llm":
		return &LLMSummaryCompactor{
			Client: client,
			Fallback: &RuleCheckpointCompactor{
				TriggerTokens: 10000,
				TriggerTurns:  12,
				KeepRecent:    5,
			},
			TriggerTokens: 10000,
			TriggerTurns:  12,
			KeepRecent:    5,
		}, nil
	default:
		return nil, fmt.Errorf("unknown compaction mode %q (expected hybrid|masking|rule|llm)", mode)
	}
}
