package service

import (
	"encoding/json"
	"strings"
	"testing"

	"go-agent-harness/internal/llm"
)

func TestAirlinePolicyCheckAndBaggageMath(t *testing.T) {
	l := NewLedger("airline")
	l.IngestToolOutput("get_user_details", `{"user_id":"u1","membership":"gold","payment_methods":{"gift_card_low":{"source":"gift_card","amount":50},"gift_card_high":{"source":"gift_card","amount":250}}}`)
	l.IngestToolOutput("get_reservation_details", `{"reservation_id":"Q69X3R","user_id":"u1","cabin":"basic_economy","created_at":"2024-05-10T10:00:00","insurance":"no","passengers":[{"first_name":"A"}]}`)

	// 1. Ineligible cancellation (Task 1 / Task 39 scenario: >24h, basic_economy, no insurance) -> prompts live flight status check
	out, ok := ExecuteLocalTool(l, "policy_check_action", `{"action":"cancel_reservation","target_id":"Q69X3R","reason":"change_of_plan"}`)
	if !ok || !strings.Contains(out, `"allowed":false`) || !strings.Contains(out, "live flight status") {
		t.Fatalf("expected cancellation check with live flight status reminder, got: %s", out)
	}

	// 2. Insufficient gift card balance detection (Task 33 scenario)
	out2, _ := ExecuteLocalTool(l, "policy_check_action", `{"action":"update_reservation_baggages","target_id":"Q69X3R","user_id":"u1","payment_id":"gift_card_low","amount_needed":100}`)
	if !strings.Contains(out2, "INSUFFICIENT GIFT CARD BALANCE") || !strings.Contains(out2, "gift_card_high") {
		t.Fatalf("expected gift card balance warning with alternative, got: %s", out2)
	}

	// 2b. Basic economy cabin upgrade IS ALLOWED when new_cabin="economy", and certificate is rejected for modifications!
	l.IngestToolOutput("get_user_details", `{"user_id":"u1","membership":"gold","payment_methods":{"certificate_1":{"source":"certificate","amount":500},"gift_card_high":{"source":"gift_card","amount":250}}}`)
	outUp, _ := ExecuteLocalTool(l, "policy_check_action", `{"action":"update_reservation_flights","target_id":"Q69X3R","user_id":"u1","new_cabin":"economy","payment_id":"gift_card_high","amount_needed":100}`)
	if !strings.Contains(outUp, `"allowed":true`) {
		t.Fatalf("expected basic_economy cabin upgrade allowed, got: %s", outUp)
	}
	outCert, _ := ExecuteLocalTool(l, "policy_check_action", `{"action":"update_reservation_flights","target_id":"Q69X3R","user_id":"u1","new_cabin":"economy","payment_id":"certificate_1"}`)
	if !strings.Contains(outCert, `"allowed":false`) || !strings.Contains(outCert, "travel certificate") {
		t.Fatalf("expected certificate rejected on modification, got: %s", outCert)
	}

	// 3. Deterministic baggage math: gold + basic_economy = 2 free bags/pax; 4 total bags for 1 pax -> 2 nonfree -> $100
	mathOut, _ := ExecuteLocalTool(l, "calc_service_math", `{"kind":"baggage","user_id":"u1","cabin":"basic_economy","passengers":1,"total_bags":4}`)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(mathOut), &parsed); err != nil {
		t.Fatal(err)
	}
	if int(parsed["nonfree_baggages"].(float64)) != 2 || int(parsed["extra_baggage_fee_usd"].(float64)) != 100 {
		t.Fatalf("unexpected baggage calc: %+v", parsed)
	}

	// 4. Pre-write gate blocks illegal cancel_reservation, basic_economy flight change, certificate on mod & first transfer
	lFresh := NewLedger("airline")
	lFresh.IngestToolOutput("get_reservation_details", `{"reservation_id":"Q69X3R","user_id":"u1","cabin":"basic_economy","created_at":"2024-05-10T10:00:00","insurance":"no"}`)
	vc := CheckExternalToolCalls(lFresh, []llm.ToolCall{{
		ID: "0", Type: "function", Function: llm.FunctionCall{Name: "cancel_reservation", Arguments: `{"reservation_id":"Q69X3R"}`},
	}})
	if !vc.Blocked || vc.Reason != "airline_ineligible_cancel_blocked" {
		t.Fatalf("expected ineligible cancel_reservation blocked by preflight, got %+v", vc)
	}
	vCert := CheckExternalToolCalls(lFresh, []llm.ToolCall{{
		ID: "0b", Type: "function", Function: llm.FunctionCall{Name: "update_reservation_flights", Arguments: `{"reservation_id":"Q69X3R","cabin":"economy","payment_id":"certificate_123"}`},
	}})
	if !vCert.Blocked || vCert.Reason != "certificate_on_modification_blocked" {
		t.Fatalf("expected certificate on modification blocked by preflight, got %+v", vCert)
	}

	v1 := CheckExternalToolCalls(l, []llm.ToolCall{{
		ID: "1", Type: "function", Function: llm.FunctionCall{Name: "update_reservation_flights", Arguments: `{"reservation_id":"Q69X3R","cabin":"basic_economy"}`},
	}})
	if !v1.Blocked || v1.Reason != "basic_economy_flight_change_blocked" {
		t.Fatalf("expected basic_economy flight change blocked, got %+v", v1)
	}

	// 4b. Ledger updates cabin after update_reservation_flights succeeds
	l.IngestToolOutput("update_reservation_flights", `{"reservation_id":"Q69X3R","user_id":"u1","cabin":"economy"}`)
	if l.Reservations["Q69X3R"].Cabin != "economy" {
		t.Fatalf("expected ledger cabin synced to economy, got %q", l.Reservations["Q69X3R"].Cabin)
	}

	v2 := CheckExternalToolCalls(l, []llm.ToolCall{{
		ID: "2", Type: "function", Function: llm.FunctionCall{Name: "transfer_to_human_agents", Arguments: `{"summary":"help"}`},
	}})
	if !v2.Blocked || v2.Reason != "anti_premature_transfer" {
		t.Fatalf("expected first transfer_to_human_agents paused for confirmation, got %+v", v2)
	}
	// Second transfer call is allowed through (no permanent lockout!)
	v3 := CheckExternalToolCalls(l, []llm.ToolCall{{
		ID: "3", Type: "function", Function: llm.FunctionCall{Name: "transfer_to_human_agents", Arguments: `{"summary":"help"}`},
	}})
	if v3.Blocked {
		t.Fatalf("expected second transfer_to_human_agents allowed, got %+v", v3)
	}
}

func TestRetailAuthAndStatusPreflightGate(t *testing.T) {
	l := NewLedger("retail")
	l.IngestToolOutput("get_order_details", `{"order_id":"#W1","status":"delivered"}`)

	// Unauthenticated write -> blocked
	v1 := CheckExternalToolCalls(l, []llm.ToolCall{{
		ID: "1", Type: "function", Function: llm.FunctionCall{Name: "return_delivered_order_items", Arguments: `{"order_id":"#W1"}`},
	}})
	if !v1.Blocked || v1.Reason != "retail_unauthenticated_write" {
		t.Fatalf("expected unauthenticated retail write blocked, got %+v", v1)
	}

	// Authenticate -> pending op on delivered order -> blocked
	l.IngestToolOutput("find_user_id_by_email", `"user_abc"`)
	v2 := CheckExternalToolCalls(l, []llm.ToolCall{{
		ID: "2", Type: "function", Function: llm.FunctionCall{Name: "cancel_pending_order", Arguments: `{"order_id":"#W1"}`},
	}})
	if !v2.Blocked || v2.Reason != "retail_order_status_mismatch" {
		t.Fatalf("expected status mismatch blocked, got %+v", v2)
	}

	// Checklist tool
	c1, _ := ExecuteLocalTool(l, "service_checklist", `{"op":"set","items":[{"id":"1","action":"return #W1"},{"id":"2","action":"exchange #W2"}]}`)
	if !strings.Contains(c1, `"pending_count":2`) {
		t.Fatalf("expected pending_count=2, got %s", c1)
	}
	c2, _ := ExecuteLocalTool(l, "service_checklist", `{"op":"done","done_id":"1"}`)
	if !strings.Contains(c2, `"pending_count":1`) {
		t.Fatalf("expected pending_count=1, got %s", c2)
	}

	// Deterministic product variant lookup (Retail Task 20 regression test)
	l.IngestToolOutput("get_product_details", `{"product_id":"p1","name":"T-Shirt","variants":{"i1":{"item_id":"i1","options":{"color":"red","size":"L"},"available":false,"price":20},"i2":{"item_id":"i2","options":{"color":"red","size":"L"},"available":true,"price":22},"i3":{"item_id":"i3","options":{"color":"blue","size":"L"},"available":true,"price":25}}}`)
	fv, _ := ExecuteLocalTool(l, "calc_service_math", `{"kind":"find_variant","product_id":"p1","options":{"color":"red","size":"L"}}`)
	if !strings.Contains(fv, `"item_id":"i2"`) || !strings.Contains(fv, `"match_count":1`) {
		t.Fatalf("expected exact available variant i2, got: %s", fv)
	}
}

func TestRankOptionsGeneralSorter(t *testing.T) {
	l := NewLedger("")
	// 1. Airline cheapest itinerary ranking
	airOut, ok := ExecuteLocalTool(l, "rank_options", `{
		"items": [
			{"id":"HAT227+HAT139","total_price":310,"available":true},
			{"id":"HAT110+HAT172","total_price":245,"available":true},
			{"id":"HAT999","total_price":190,"available":false}
		],
		"filters": {"available": true},
		"sort_by": "total_price",
		"order": "asc",
		"top_k": 2
	}`)
	if !ok {
		t.Fatalf("rank_options not executed")
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(airOut), &parsed); err != nil {
		t.Fatal(err)
	}
	best := parsed["best"].(map[string]any)
	if best["id"] != "HAT110+HAT172" || int(parsed["matched_count"].(float64)) != 2 {
		t.Fatalf("expected HAT110+HAT172 as best available option, got: %s", airOut)
	}
}
