package harness

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go-agent-harness/internal/llm"
)

type concurrentFakeLLM struct {
	mu          sync.Mutex
	inFlight    int32
	maxInFlight int32
	modelsSeen  []string
	childSawSub bool
}

func (f *concurrentFakeLLM) Chat(ctx context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	// Detect whether this is the root agent or an isolated sub-agent from its dedicated system prompt.
	isSub := len(req.Messages) >= 1 && strings.Contains(req.Messages[0].Content, "strictly READ-ONLY")
	if isSub {
		cur := atomic.AddInt32(&f.inFlight, 1)
		f.mu.Lock()
		if cur > f.maxInFlight {
			f.maxInFlight = cur
		}
		f.modelsSeen = append(f.modelsSeen, req.Model)
		for _, td := range req.Tools {
			if td.Function.Name == "run_subagents" {
				f.childSawSub = true
			}
		}
		f.mu.Unlock()
		time.Sleep(120 * time.Millisecond)
		atomic.AddInt32(&f.inFlight, -1)

		return &llm.ChatResponse{
			Choices: []struct {
				Message      llm.Message `json:"message"`
				FinishReason string      `json:"finish_reason"`
			}{
				{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{{
							ID:   "sub_fin",
							Type: "function",
							Function: llm.FunctionCall{
								Name:      "finish",
								Arguments: `{"summary":"subtask findings ok"}`,
							},
						}},
					},
					FinishReason: "tool_calls",
				},
			},
			Usage: llm.Usage{PromptTokens: 200, CompletionTokens: 50, TotalTokens: 250},
		}, nil
	}

	// Root agent turn 1: fan out 3 concurrent subagents (2 fast readonly + 1 reasoner readonly).
	if len(req.Messages) == 2 {
		return &llm.ChatResponse{
			Choices: []struct {
				Message      llm.Message `json:"message"`
				FinishReason string      `json:"finish_reason"`
			}{
				{
					Message: llm.Message{
						Role: "assistant",
						ToolCalls: []llm.ToolCall{{
							ID:   "root_sub",
							Type: "function",
							Function: llm.FunctionCall{
								Name: "run_subagents",
								Arguments: `{"tasks":[
									{"id":"a","role":"Explorer A","prompt":"inspect module A","mode":"readonly","model":"fast"},
									{"id":"b","role":"Explorer B","prompt":"inspect module B","mode":"readonly","model":"fast"},
									{"id":"c","role":"Math Analyst","prompt":"verify theorem C","mode":"readonly","model":"reason"}
								]}`,
							},
						}},
					},
					FinishReason: "tool_calls",
				},
			},
			Usage: llm.Usage{PromptTokens: 300, CompletionTokens: 80, TotalTokens: 380},
		}, nil
	}

	// Root agent turn 2: finish after aggregating subagent results.
	return &llm.ChatResponse{
		Choices: []struct {
			Message      llm.Message `json:"message"`
			FinishReason string      `json:"finish_reason"`
		}{
			{
				Message: llm.Message{
					Role: "assistant",
					ToolCalls: []llm.ToolCall{{
						ID:   "root_fin",
						Type: "function",
						Function: llm.FunctionCall{
							Name:      "finish",
							Arguments: `{"summary":"aggregated 3 parallel subagents"}`,
						},
					}},
				},
				FinishReason: "tool_calls",
			},
		},
		Usage: llm.Usage{PromptTokens: 500, CompletionTokens: 40, TotalTokens: 540},
	}, nil
}

func TestConcurrentSubagentsFanOutAndTelemetryRollup(t *testing.T) {
	client := &concurrentFakeLLM{}
	cfg := Config{
		Model:                  "deepseek-chat",
		ReasonModel:            "deepseek-reasoner",
		ModelMode:              "fixed",
		MaxSteps:               10,
		EnableGuardrails:       true,
		EnableSubagents:        true,
		MaxSubagentConcurrency: 3,
	}
	runner := &Runner{
		Client: client,
		Tools:  BuildRegistry(t.TempDir(), cfg, nil),
		Cfg:    cfg,
	}

	sum, err := runner.Run(context.Background(), "divide and conquer this large task")
	if err != nil {
		t.Fatalf("runner.Run error: %v", err)
	}
	if !sum.Finished || sum.SubagentCalls != 3 {
		t.Fatalf("expected Finished=true and SubagentCalls=3, got %+v", sum)
	}
	if client.maxInFlight < 2 {
		t.Fatalf("expected true concurrent subagent execution (maxInFlight>=2), got %d", client.maxInFlight)
	}
	if client.childSawSub {
		t.Fatalf("recursion guard violated: child subagent was exposed to run_subagents tool")
	}
	// Root tokens (380 + 540 = 920) + 3 subagents (3 * 250 = 750) = 1670
	if sum.TotalTokens != 1670 {
		t.Fatalf("expected rolled-up TotalTokens=1670, got %d", sum.TotalTokens)
	}
	sawFast, sawReason := false, false
	for _, m := range client.modelsSeen {
		if m == "deepseek-chat" {
			sawFast = true
		}
		if m == "deepseek-reasoner" {
			sawReason = true
		}
	}
	if !sawFast || !sawReason {
		t.Fatalf("expected heterogeneous subagent models (fast + reasoner), saw %v", client.modelsSeen)
	}
}
