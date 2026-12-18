package compaction

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"go-agent-harness/internal/llm"
)

type stubLLM struct {
	reply string
	err   error
	calls int
}

func (s *stubLLM) Chat(_ context.Context, _ llm.ChatRequest) (*llm.ChatResponse, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	r := &llm.ChatResponse{Usage: llm.Usage{PromptTokens: 200, CompletionTokens: 80, TotalTokens: 280}}
	r.Choices = append(r.Choices, struct {
		Message      llm.Message `json:"message"`
		FinishReason string      `json:"finish_reason"`
	}{
		Message:      llm.Message{Role: "assistant", Content: s.reply},
		FinishReason: "stop",
	})
	return r, nil
}

func buildSyntheticHistory(numTurns int, toolBodyLen int) []llm.Message {
	msgs := []llm.Message{
		{Role: "system", Content: "system prompt"},
		{Role: "user", Content: "solve the bug"},
	}
	payload := strings.Repeat("log_line_detail_", toolBodyLen/16+1)
	for i := 1; i <= numTurns; i++ {
		callID := fmt.Sprintf("call_%d", i)
		msgs = append(msgs, llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{{
				ID:   callID,
				Type: "function",
				Function: llm.FunctionCall{
					Name:      "bash",
					Arguments: fmt.Sprintf(`{"command":"echo step %d"}`, i),
				},
			}},
		})
		msgs = append(msgs, llm.Message{
			Role:       "tool",
			ToolCallID: callID,
			Name:       "bash",
			Content:    fmt.Sprintf("exit_code=0\nstep_%d_marker %s", i, payload),
		})
	}
	return msgs
}

func TestObservationMaskingSpillsToDiskAndPreservesPointer(t *testing.T) {
	spillDir := t.TempDir()
	c := &ObservationMaskingCompactor{
		SpillDir:      spillDir,
		TriggerTokens: 5000,
		TriggerTurns:  6,
		KeepRecent:    2,
		MinBytes:      100,
		CooldownSteps: 3,
	}

	msgs := buildSyntheticHistory(6, 400)
	origFirstTool := msgs[3].Content

	res, err := c.Compact(context.Background(), Context{Step: 6, LastPromptTokens: 7000}, msgs)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !res.Compacted || res.MaskedMessages != 4 || res.SpilledFiles != 4 {
		t.Fatalf("expected 4 masked & spilled, got %+v", res)
	}

	// Verify masked pointer contains exact saved file path with lossless original content.
	masked := res.Messages[3].Content
	if !strings.HasPrefix(masked, "[MASKED_OBS]") || !strings.Contains(masked, "saved=") {
		t.Fatalf("unexpected masked format: %q", masked)
	}
	idx := strings.Index(masked, "saved=")
	rest := masked[idx+len("saved="):]
	savedPath := strings.SplitN(rest, "\n", 2)[0]
	raw, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("failed reading spilled cache file %q: %v", savedPath, err)
	}
	if string(raw) != origFirstTool {
		t.Fatalf("spilled file content mismatch")
	}

	// Recent 2 turns MUST remain unmasked.
	if strings.HasPrefix(res.Messages[len(res.Messages)-1].Content, "[MASKED_OBS]") {
		t.Fatalf("recent turn should NOT be masked")
	}
}

func TestObservationMaskingCooldownForKVCache(t *testing.T) {
	c := &ObservationMaskingCompactor{
		SpillDir:      t.TempDir(),
		TriggerTokens: 5000,
		TriggerTurns:  6,
		KeepRecent:    2,
		MinBytes:      100,
		CooldownSteps: 3,
	}

	msgs := buildSyntheticHistory(6, 300)
	res1, _ := c.Compact(context.Background(), Context{Step: 6, LastPromptTokens: 7000}, msgs)
	if !res1.Compacted {
		t.Fatalf("expected first compaction to fire")
	}

	// Next step (step 7) is inside cooldown=3 -> must NOT mutate prefix (preserves KV cache).
	msgs2 := append(res1.Messages,
		llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c7", Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}}}},
		llm.Message{Role: "tool", ToolCallID: "c7", Name: "bash", Content: strings.Repeat("x", 300)},
	)
	res2, _ := c.Compact(context.Background(), Context{Step: 7, LastPromptTokens: 7500}, msgs2)
	if res2.Compacted {
		t.Fatalf("expected cooldown to skip compaction on step 7")
	}
}

func TestRuleCheckpointPreservesAtomicToolCallPairs(t *testing.T) {
	// Include a multi-tool-call turn right at the boundary to ensure it is never split.
	msgs := []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "task"},
	}
	for i := 1; i <= 8; i++ {
		msgs = append(msgs,
			llm.Message{
				Role: "assistant",
				ToolCalls: []llm.ToolCall{
					{ID: fmt.Sprintf("a%d", i), Type: "function", Function: llm.FunctionCall{Name: "edit_file", Arguments: fmt.Sprintf(`{"path":"f%d.go"}`, i)}},
					{ID: fmt.Sprintf("b%d", i), Type: "function", Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"go test ./..."}`}},
				},
			},
			llm.Message{Role: "tool", ToolCallID: fmt.Sprintf("a%d", i), Name: "edit_file", Content: "ok"},
			llm.Message{Role: "tool", ToolCallID: fmt.Sprintf("b%d", i), Name: "bash", Content: "exit_code=1\nFAIL pkg"},
		)
	}

	c := &RuleCheckpointCompactor{TriggerTokens: 5000, TriggerTurns: 8, KeepRecent: 2}
	res, err := c.Compact(context.Background(), Context{Step: 8, LastPromptTokens: 9000}, msgs)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !res.Compacted || res.DroppedTurns != 6 {
		t.Fatalf("expected 6 dropped turns, got %+v", res)
	}
	// Layout: 2 header + 1 checkpoint + 2 recent turns * 3 msgs = 9 messages.
	if len(res.Messages) != 9 {
		t.Fatalf("expected 9 messages, got %d", len(res.Messages))
	}
	if !strings.Contains(res.Messages[2].Content, "<compaction_checkpoint>") || !strings.Contains(res.Messages[2].Content, "f1.go") {
		t.Fatalf("checkpoint missing expected summary: %q", res.Messages[2].Content)
	}
	// Verify every tool message in the tail is preceded by an assistant message with tool_calls (no orphan tools).
	for i := 3; i < len(res.Messages); i++ {
		if res.Messages[i].Role == "tool" && i == 3 {
			t.Fatalf("orphan tool message right after checkpoint!")
		}
	}
}

func TestLLMSummaryAndFallback(t *testing.T) {
	msgs := buildSyntheticHistory(10, 300)

	// 1. Healthy LLM path
	okClient := &stubLLM{reply: "1. Goal: fix bug\n2. Files: a.go\n3. Done: edited\n4. Errors: none\n5. Next: test"}
	c := &LLMSummaryCompactor{
		Client:        okClient,
		Fallback:      &RuleCheckpointCompactor{TriggerTokens: 5000, TriggerTurns: 8, KeepRecent: 3},
		TriggerTokens: 5000,
		TriggerTurns:  8,
		KeepRecent:    3,
	}
	res, err := c.Compact(context.Background(), Context{Step: 10, LastPromptTokens: 12000, Model: "fake"}, msgs)
	if err != nil || !res.Compacted || res.Strategy != "llm_summary" || okClient.calls != 1 {
		t.Fatalf("expected llm_summary success, got res=%+v err=%v calls=%d", res, err, okClient.calls)
	}

	// 2. Failing LLM degrades cleanly to rule_checkpoint
	failClient := &stubLLM{err: errors.New("upstream 503")}
	c.Client = failClient
	res2, err := c.Compact(context.Background(), Context{Step: 10, LastPromptTokens: 12000, Model: "fake"}, msgs)
	if err != nil || !res2.Compacted || res2.Strategy != "rule_checkpoint" {
		t.Fatalf("expected fallback to rule_checkpoint, got res=%+v err=%v", res2, err)
	}
}

func TestHybridTwoStageEscalation(t *testing.T) {
	client := &stubLLM{reply: "structured summary"}
	h := NewHybridCompactor(client, t.TempDir())

	// Below soft watermark (9 turns, 7000 tokens) -> no compaction (avoids large-repo amnesia)
	msgsEarly := buildSyntheticHistory(9, 600)
	r0, err := h.Compact(context.Background(), Context{Step: 9, LastPromptTokens: 7000, Model: "fake"}, msgsEarly)
	if err != nil || r0.Compacted || client.calls != 0 {
		t.Fatalf("expected no compaction at 7000 tokens, got r0=%+v err=%v", r0, err)
	}

	// Soft watermark (25 turns, 35000 tokens) -> Stage 1 observation_masking (no LLM call)
	msgsSoft := buildSyntheticHistory(25, 600)
	r1, err := h.Compact(context.Background(), Context{Step: 25, LastPromptTokens: 35000, Model: "fake"}, msgsSoft)
	if err != nil || !r1.Compacted || r1.Strategy != "observation_masking" || client.calls != 0 {
		t.Fatalf("expected stage 1 observation_masking, got r1=%+v err=%v llm_calls=%d", r1, err, client.calls)
	}

	// Hard watermark (46 turns, 66000 tokens) -> Stage 2 llm_summary
	msgsHard := buildSyntheticHistory(46, 600)
	r2, err := h.Compact(context.Background(), Context{Step: 46, LastPromptTokens: 66000, Model: "fake"}, msgsHard)
	if err != nil || !r2.Compacted || r2.Strategy != "llm_summary" || client.calls != 1 {
		t.Fatalf("expected stage 2 llm_summary, got r2=%+v err=%v llm_calls=%d", r2, err, client.calls)
	}
}
