package skills

import (
	"strings"
	"testing"

	"go-agent-harness/internal/llm"
)

func TestHookEngineV2DomainAgnosticTriggers(t *testing.T) {
	tools := []llm.ToolDef{
		{Type: "function", Function: llm.FunctionDef{Name: "get_account"}},
		{Type: "function", Function: llm.FunctionDef{Name: "get_usage_details"}},
		{Type: "function", Function: llm.FunctionDef{Name: "search_plans"}},
		{Type: "function", Function: llm.FunctionDef{Name: "update_plan"}},
		{Type: "function", Function: llm.FunctionDef{Name: "transfer_to_human_agents"}},
	}
	eng := NewHookEngine(tools)

	// 1. Short single-intent user message should NOT trigger composite-request-decomposition.
	if inj := eng.OnUserMessage("Hi, can you check my account status?"); inj != nil {
		t.Fatalf("expected no hook on short single-intent message, got %+v", inj)
	}

	// 2. Multi-intent user message with multiple IDs triggers composite-request-decomposition ONCE.
	multiMsg := "Hi, I need to cancel item #A1002 and also update my billing address on account #B9981, then switch my plan."
	inj := eng.OnUserMessage(multiMsg)
	if inj == nil || inj.Name != "composite-request-decomposition" {
		t.Fatalf("expected composite-request-decomposition, got %+v", inj)
	}
	if second := eng.OnUserMessage(multiMsg); second != nil {
		t.Fatalf("expected at-most-once firing for composite-request-decomposition, got %+v", second)
	}

	// 3. Single entity JSON lookup should NOT fire removed state-gated-mutation hook.
	entityJSON := `{"account_id":"B9981","status":"active","tier":"standard","balance":42.5}`
	if inj := eng.OnToolOutput("get_account", entityJSON); inj != nil {
		t.Fatalf("expected no hook on single entity lookup in v2, got %+v", inj)
	}

	// 4. Multi-candidate JSON list triggers multi-constraint-selection ONCE (strict fallback rule).
	optionsJSON := `[{"plan_id":"P1","price":30,"speed":"100M"},{"plan_id":"P2","price":50,"speed":"500M"}]`
	inj = eng.OnToolOutput("search_plans", optionsJSON)
	if inj == nil || inj.Name != "multi-constraint-selection" {
		t.Fatalf("expected multi-constraint-selection, got %+v", inj)
	}
	if !strings.Contains(inj.Body, "out-of-spec alternatives") {
		t.Fatalf("expected tightened fallback guidance in multi-constraint-selection, got: %s", inj.Body)
	}
	if second := eng.OnToolOutput("search_plans", optionsJSON); second != nil {
		t.Fatalf("expected at-most-once firing for multi-constraint-selection, got %+v", second)
	}

	// 5. Normal read/write tool calls are NOT intercepted by pre-escalation-audit.
	readCall := []llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "get_account", Arguments: "{}"}}}
	if inj := eng.OnBeforeToolCalls(readCall); inj != nil {
		t.Fatalf("expected no intercept on normal read tool call, got %+v", inj)
	}
	eng.RecordToolCalls(readCall)

	// 6. Premature transfer with uncalled read-only tools IS intercepted ONCE with uncalled list.
	transferCall := []llm.ToolCall{{ID: "c2", Function: llm.FunctionCall{Name: "transfer_to_human_agents", Arguments: "{}"}}}
	inj = eng.OnBeforeToolCalls(transferCall)
	if inj == nil || inj.Name != "pre-escalation-audit" {
		t.Fatalf("expected pre-escalation-audit intercept, got %+v", inj)
	}
	if !strings.Contains(inj.Body, "get_usage_details") || strings.Contains(inj.Body, "get_account") {
		t.Fatalf("expected uncalled read tools (get_usage_details) without already-called get_account, got: %s", inj.Body)
	}
	// Second transfer attempt passes straight through (at-most-once).
	if second := eng.OnBeforeToolCalls(transferCall); second != nil {
		t.Fatalf("expected second transfer attempt to pass through, got %+v", second)
	}

	// 7. Verify none of the injected bodies contain hardcoded domain-specific nouns.
	fresh := NewHookEngine(tools)
	for _, body := range []string{
		fresh.OnUserMessage(multiMsg).Body,
		fresh.OnToolOutput("search_plans", optionsJSON).Body,
		fresh.OnBeforeToolCalls(transferCall).Body,
	} {
		low := strings.ToLower(body)
		for _, forbidden := range []string{"airline", "flight", "reservation", "baggage", "retail", "shipping", "telecom", "sim card"} {
			if strings.Contains(low, forbidden) {
				t.Fatalf("domain-agnostic hook body must not mention %q: %s", forbidden, body)
			}
		}
	}
}

func TestHookEngineV3PreEscalationSurfacesInactiveFlagsEvenWhenAllReadsCalled(t *testing.T) {
	tools := []llm.ToolDef{
		{Type: "function", Function: llm.FunctionDef{Name: "get_account"}},
		{Type: "function", Function: llm.FunctionDef{Name: "transfer_to_human_agents"}},
	}
	eng := NewHookEngine(tools)
	// All read-only tools have already been called!
	eng.RecordToolCalls([]llm.ToolCall{{ID: "c1", Function: llm.FunctionCall{Name: "get_account", Arguments: "{}"}}})
	// Tool output contains a disabled/false capability flag (domain-agnostic).
	eng.OnToolOutput("get_account", `{"account_id":"A1","status":"active","feature_x_enabled":false,"auto_sync":"disabled"}`)

	transferCall := []llm.ToolCall{{ID: "c2", Function: llm.FunctionCall{Name: "transfer_to_human_agents", Arguments: "{}"}}}
	inj := eng.OnBeforeToolCalls(transferCall)
	if inj == nil || inj.Name != "pre-escalation-audit" {
		t.Fatalf("expected pre-escalation-audit to fire on inactive flags even when all read tools were called, got %+v", inj)
	}
	if !strings.Contains(inj.Body, "feature_x_enabled=false") || !strings.Contains(inj.Body, "auto_sync=disabled") {
		t.Fatalf("expected inactive flags surfaced in pre-escalation-audit body, got: %s", inj.Body)
	}
}
