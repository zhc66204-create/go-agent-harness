package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"go-agent-harness/internal/llm"
)

func TestServeStdioConversationalBridge(t *testing.T) {
	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			// Turn 1: model calls external business tool get_order_details
			makeToolTurn("call_1", "get_order_details", `{"order_id":"#W123"}`),
			// Turn 2: model replies to user after receiving tool output
			{
				Choices: []struct {
					Message      llm.Message `json:"message"`
					FinishReason string      `json:"finish_reason"`
				}{
					{
						Message:      llm.Message{Role: "assistant", Content: "Your order #W123 is pending. Would you like me to cancel it?"},
						FinishReason: "stop",
					},
				},
				Usage: llm.Usage{PromptTokens: 400, CompletionTokens: 20, TotalTokens: 420},
			},
		},
	}

	runner := &Runner{
		Client: client,
		Cfg: Config{
			Model:            "deepseek-chat",
			ModelMode:        "fixed",
			EnableGuardrails: true,
		},
	}

	input := strings.Join([]string{
		`{"type":"init","domain_policy":"Always confirm before canceling.","tools":[{"type":"function","function":{"name":"get_order_details","description":"Fetch order","parameters":{"type":"object"}}}]}`,
		`{"type":"step","messages":[{"role":"user","content":"Check my order #W123"}]}`,
		`{"type":"step","messages":[{"role":"tool","tool_call_id":"call_1","name":"get_order_details","content":"{\"status\":\"pending\"}"}]}`,
		`{"type":"close"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := runner.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 NDJSON responses (ready, tool_call, reply, closed), got %d:\n%s", len(lines), out.String())
	}

	var r1, r2, r3, r4 StdioResponse
	_ = json.Unmarshal([]byte(lines[0]), &r1)
	_ = json.Unmarshal([]byte(lines[1]), &r2)
	_ = json.Unmarshal([]byte(lines[2]), &r3)
	_ = json.Unmarshal([]byte(lines[3]), &r4)

	if r1.Type != "ready" {
		t.Fatalf("expected ready, got %+v", r1)
	}
	if r2.Type != "assistant" || len(r2.ToolCalls) != 1 || r2.ToolCalls[0].Function.Name != "get_order_details" {
		t.Fatalf("expected tool call get_order_details, got %+v", r2)
	}
	if r3.Type != "assistant" || !strings.Contains(r3.Content, "#W123") {
		t.Fatalf("expected user reply mentioning #W123, got %+v", r3)
	}
	if r4.Type != "closed" || r4.Summary == nil || r4.Summary.Steps != 2 {
		t.Fatalf("expected closed summary with 2 steps, got %+v", r4)
	}
}

func TestServeStdioEventDrivenSkillHooksZeroToolBloat(t *testing.T) {
	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			// Turn 1: model calls get_record
			makeToolTurn("call_1", "get_record", `{"id":"R1"}`),
			// Turn 2: model attempts premature transfer -> intercepted ONCE by pre-escalation-audit
			makeToolTurn("call_2", "transfer_to_human_agents", `{"summary":"giving up"}`),
			// Turn 3 (in-process retry): model checks missed read tool get_usage_details instead!
			makeToolTurn("call_3", "get_usage_details", `{"id":"R1"}`),
		},
	}

	runner := &Runner{
		Client: client,
		Cfg: Config{
			Model:            "deepseek-chat",
			ModelMode:        "fixed",
			SkillMode:        "hooks",
			EnableGuardrails: true,
		},
	}

	input := strings.Join([]string{
		`{"type":"init","domain_policy":"Resolve issues when possible.","tools":[{"type":"function","function":{"name":"get_record","description":"Read record","parameters":{"type":"object"}}},{"type":"function","function":{"name":"get_usage_details","description":"Read usage","parameters":{"type":"object"}}},{"type":"function","function":{"name":"transfer_to_human_agents","description":"Transfer","parameters":{"type":"object"}}}]}`,
		`{"type":"step","messages":[{"role":"user","content":"Please update record #R1001 and also cancel item #R2002 after checking both."}]}`,
		`{"type":"step","messages":[{"role":"tool","tool_call_id":"call_1","name":"get_record","content":"{\"id\":\"R1001\",\"status\":\"active\",\"tier\":\"pro\"}"}]}`,
		`{"type":"close"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := runner.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var step2Resp, closed StdioResponse
	_ = json.Unmarshal([]byte(lines[2]), &step2Resp)
	_ = json.Unmarshal([]byte(lines[len(lines)-1]), &closed)
	if len(step2Resp.ToolCalls) != 1 || step2Resp.ToolCalls[0].Function.Name != "get_usage_details" {
		t.Fatalf("expected pre-escalation-audit to redirect transfer to get_usage_details, got %+v", step2Resp.ToolCalls)
	}
	if closed.Summary == nil {
		t.Fatalf("expected summary in closed response")
	}
	if closed.Summary.LocalToolCalls != 0 {
		t.Fatalf("hooks mode must have 0 local tool calls, got %d", closed.Summary.LocalToolCalls)
	}
	if len(closed.Summary.SkillsLoaded) != 2 {
		t.Fatalf("expected 2 event-driven hooks fired (composite + pre-escalation-audit), got %v", closed.Summary.SkillsLoaded)
	}
}
