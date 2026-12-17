package compaction

import (
	"context"
	_ "embed"
	"fmt"
	"strings"

	"go-agent-harness/internal/llm"
)

//go:embed prompts/compact.md
var compactPromptTemplate string

// LLMSummaryCompactor synthesizes older atomic turns into a structured 5-section
// <compaction_checkpoint> via a secondary LLM call (similar to Claude Code /compact & OpenHands LLMSummarizingCondenser).
// If the LLM call fails, it transparently degrades to Fallback (RuleCheckpointCompactor).
type LLMSummaryCompactor struct {
	Client        llm.Client
	Fallback      Compactor
	TriggerTokens int
	TriggerTurns  int
	KeepRecent    int
}

func (c *LLMSummaryCompactor) Name() string { return "llm_summary" }

func (c *LLMSummaryCompactor) Compact(ctx context.Context, cctx Context, messages []llm.Message) (Result, error) {
	keepRecent := c.KeepRecent
	if keepRecent <= 0 {
		keepRecent = 5
	}
	triggerTokens := c.TriggerTokens
	if triggerTokens <= 0 {
		triggerTokens = 10000
	}
	triggerTurns := c.TriggerTurns
	if triggerTurns <= 0 {
		triggerTurns = 12
	}

	header, turns := splitHeaderAndTurns(messages)
	if len(turns) <= keepRecent+1 {
		return Result{Messages: messages}, nil
	}
	if cctx.LastPromptTokens < triggerTokens && len(turns) < triggerTurns {
		return Result{Messages: messages}, nil
	}

	if c.Client == nil {
		if c.Fallback != nil {
			return c.Fallback.Compact(ctx, cctx, messages)
		}
		return Result{Messages: messages}, nil
	}

	dropCount := len(turns) - keepRecent
	oldTurns := turns[:dropCount]
	recentTurns := turns[dropCount:]

	transcript := renderTurnsForSummary(oldTurns, 16000)
	prompt := strings.TrimSpace(compactPromptTemplate) + "\n" + transcript

	resp, err := c.Client.Chat(ctx, llm.ChatRequest{
		Model: cctx.Model,
		Messages: []llm.Message{
			{Role: "system", Content: "You are a precise technical state-compactor for an autonomous Linux/coding agent (modeled on Claude Code compaction). Maximize factual recall of paths, offsets, code snippets, and verified findings while eliminating redundant terminal noise."},
			{Role: "user", Content: prompt},
		},
		Temperature: 0,
	})
	if err != nil || len(resp.Choices) == 0 || strings.TrimSpace(resp.Choices[0].Message.Content) == "" {
		if c.Fallback != nil {
			return c.Fallback.Compact(ctx, cctx, messages)
		}
		return Result{Messages: messages}, err
	}

	checkpoint := fmt.Sprintf("<compaction_checkpoint>\n%s\n</compaction_checkpoint>", strings.TrimSpace(resp.Choices[0].Message.Content))
	out := flattenTurns(header, []llm.Message{{Role: "user", Content: checkpoint}}, recentTurns)
	return Result{
		Messages:     out,
		Compacted:    true,
		Strategy:     c.Name(),
		DroppedTurns: dropCount,
		Note:         fmt.Sprintf("summarized %d old turns via LLM (%d summary tokens)", dropCount, resp.Usage.TotalTokens),
	}, nil
}

func renderTurnsForSummary(turns []Turn, maxChars int) string {
	var b strings.Builder
	for i, t := range turns {
		fmt.Fprintf(&b, "[Turn %d]\n", i+1)
		for _, m := range t.Messages {
			switch m.Role {
			case "assistant":
				if strings.TrimSpace(m.Content) != "" {
					fmt.Fprintf(&b, "assistant: %s\n", truncateText(m.Content, 300))
				}
				for _, tc := range m.ToolCalls {
					fmt.Fprintf(&b, "call %s(%s)\n", tc.Function.Name, truncateText(tc.Function.Arguments, 240))
				}
			case "tool":
				fmt.Fprintf(&b, "tool[%s]: %s\n", m.Name, truncateText(m.Content, 400))
			case "user":
				fmt.Fprintf(&b, "user: %s\n", truncateText(m.Content, 300))
			}
		}
		if b.Len() >= maxChars {
			b.WriteString("\n... [earlier trajectory truncated for summarizer input]\n")
			break
		}
	}
	return b.String()
}

func truncateText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
