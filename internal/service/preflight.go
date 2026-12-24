package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"go-agent-harness/internal/llm"
)

// PreflightVerdict is the deterministic decision of the Pre-Write Policy Gate.
type PreflightVerdict struct {
	Blocked bool
	Reason  string
	Message string
}

// CheckExternalToolCalls inspects planned external write tool calls against the Ledger BEFORE
// forwarding them to the external domain database. Returns Blocked=true with a clear correction
// reminder if a hard policy violation or premature human transfer is detected.
func CheckExternalToolCalls(ledger *Ledger, calls []llm.ToolCall) PreflightVerdict {
	if ledger == nil || len(calls) == 0 {
		return PreflightVerdict{}
	}
	for _, tc := range calls {
		name := tc.Function.Name
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)

		switch name {
		case "transfer_to_human_agents":
			if !ledger.TransferWarnedOnce {
				ledger.TransferWarnedOnce = true
				return PreflightVerdict{
					Blocked: true,
					Reason:  "anti_premature_transfer",
					Message: "[HARNESS PRE-WRITE GATE] Pause before transferring to a human agent: double-check `<policy>` to confirm whether this request (e.g., changing cabin on basic economy, modifying/cancelling multiple reservations, or denying an ineligible request) can actually be handled directly by you. If it truly cannot be handled within your tools/policy, call `transfer_to_human_agents` again to proceed.",
				}
			}

		case "update_reservation_flights":
			rid, _ := args["reservation_id"].(string)
			if res, ok := ledger.Reservations[rid]; ok {
				if res.Cabin == "basic_economy" || res.Cabin == "basic economy" {
					// Check if the user is actually trying to change cabin vs flights.
					newCabin, _ := args["cabin"].(string)
					if newCabin == "" || strings.EqualFold(newCabin, "basic_economy") || strings.EqualFold(newCabin, "basic economy") {
						return PreflightVerdict{
							Blocked: true,
							Reason:  "basic_economy_flight_change_blocked",
							Message: fmt.Sprintf("[HARNESS PRE-WRITE GATE] BLOCKED: Reservation %s has cabin='basic_economy'. Per Airline Policy, basic economy flights CANNOT be modified (only cabin upgrades or adding baggage are allowed). Deny the flight change or offer a cabin upgrade instead.", rid),
						}
					}
				}
			}

		case "cancel_pending_order", "modify_pending_order_address", "modify_pending_order_payment", "modify_pending_order_items", "return_delivered_order_items", "exchange_delivered_order_items":
			if ledger.Domain == "retail" && !ledger.Authenticated {
				return PreflightVerdict{
					Blocked: true,
					Reason:  "retail_unauthenticated_write",
					Message: "[HARNESS PRE-WRITE GATE] BLOCKED: Per Retail Policy, you MUST authenticate the user via `find_user_id_by_email` or `find_user_id_by_name_zip` before modifying any order.",
				}
			}
			oid, _ := args["order_id"].(string)
			if ord, ok := ledger.Orders[oid]; ok {
				isPendingOp := strings.Contains(name, "pending")
				if isPendingOp && ord.Status != "pending" {
					return PreflightVerdict{
						Blocked: true,
						Reason:  "retail_order_status_mismatch",
						Message: fmt.Sprintf("[HARNESS PRE-WRITE GATE] BLOCKED: Order %s has status=%q, so %s is forbidden (only 'pending' orders allowed).", oid, ord.Status, name),
					}
				}
				if !isPendingOp && ord.Status != "delivered" {
					return PreflightVerdict{
						Blocked: true,
						Reason:  "retail_order_status_mismatch",
						Message: fmt.Sprintf("[HARNESS PRE-WRITE GATE] BLOCKED: Order %s has status=%q, so %s is forbidden (only 'delivered' orders allowed).", oid, ord.Status, name),
					}
				}
			}
		}
	}
	return PreflightVerdict{}
}
