package service

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"go-agent-harness/internal/llm"
)

// LocalToolNames lists the deterministic Go customer-service tools.
var LocalToolNames = map[string]bool{
	"policy_check_action": true,
	"calc_service_math":   true,
	"service_checklist":   true,
	"rank_options":        true,
}

// LocalToolDefinitions returns OpenAI tool definitions for the requested bound tool names.
func LocalToolDefinitions(boundNames []string) []llm.ToolDef {
	allow := make(map[string]bool, len(boundNames))
	for _, n := range boundNames {
		allow[n] = true
	}
	var out []llm.ToolDef
	if allow["policy_check_action"] {
		out = append(out, policyCheckDef())
	}
	if allow["calc_service_math"] {
		out = append(out, calcServiceMathDef())
	}
	if allow["service_checklist"] {
		out = append(out, serviceChecklistDef())
	}
	if allow["rank_options"] {
		out = append(out, rankOptionsDef())
	}
	return out
}

// ExecuteLocalTool runs one deterministic Go local tool in-process (<1ms, zero external API calls).
func ExecuteLocalTool(ledger *Ledger, name, rawArgs string) (string, bool) {
	switch name {
	case "policy_check_action":
		return execPolicyCheck(ledger, rawArgs), true
	case "calc_service_math":
		return execCalcServiceMath(ledger, rawArgs), true
	case "service_checklist":
		return execServiceChecklist(ledger, rawArgs), true
	case "rank_options":
		return execRankOptions(rawArgs), true
	default:
		return "", false
	}
}

func policyCheckDef() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "policy_check_action",
			Description: "Deterministically verify whether a planned customer-service write action (cancel, modify, return, exchange, baggage, certificate) complies with domain policy using the session entity ledger. ALWAYS call before irreversible write tools.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"description": "Target write tool name (e.g. 'cancel_reservation', 'update_reservation_flights', 'update_reservation_baggages', 'send_certificate', 'cancel_pending_order', 'modify_pending_order_items', 'return_delivered_order_items', 'exchange_delivered_order_items').",
					},
					"target_id": map[string]any{
						"type":        "string",
						"description": "Reservation ID (e.g. 'Q69X3R') or Order ID (e.g. '#W1234567').",
					},
					"user_id": map[string]any{
						"type":        "string",
						"description": "User ID if known.",
					},
					"reason": map[string]any{
						"type":        "string",
						"description": "Cancellation/compensation reason (e.g. 'change_of_plan', 'airline_cancelled', 'health', 'weather', 'delayed', 'no longer needed', 'ordered by mistake').",
					},
					"new_cabin": map[string]any{
						"type":        "string",
						"description": "Target cabin class when calling update_reservation_flights (e.g. 'economy', 'business', 'basic_economy'). Required when upgrading a basic_economy reservation.",
					},
					"payment_id": map[string]any{
						"type":        "string",
						"description": "Planned payment/refund method ID (e.g. 'gift_card_6941833', 'credit_card_123').",
					},
					"amount_needed": map[string]any{
						"type":        "number",
						"description": "Positive dollar amount the user needs to pay (0 if refund or no charge).",
					},
					"airline_cancelled": map[string]any{
						"type":        "boolean",
						"description": "Set true if you verified via flight lookup that the airline cancelled a flight in the reservation.",
					},
				},
				"required": []string{"action"},
			},
		},
	}
}

func calcServiceMathDef() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "calc_service_math",
			Description: "Deterministic domain helper for things standard arithmetic cannot do: airline free baggage allowance & fees ('baggage'), compensation certificates ('compensation'), filtering eligible gift cards/credit cards ('payment_check'), and exact product variant lookup ('find_variant'). Use the environment's `calculate` tool for ordinary arithmetic.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"kind": map[string]any{
						"type":        "string",
						"description": "Operation type: 'baggage' | 'compensation' | 'payment_check' | 'find_variant'.",
					},
					"user_id": map[string]any{
						"type":        "string",
						"description": "User ID to look up membership level and gift card balances from the session ledger.",
					},
					"membership": map[string]any{
						"type":        "string",
						"description": "Airline membership: 'regular' | 'silver' | 'gold'.",
					},
					"cabin": map[string]any{
						"type":        "string",
						"description": "Airline cabin: 'basic_economy' | 'economy' | 'business'.",
					},
					"passengers": map[string]any{
						"type":        "integer",
						"description": "Number of passengers.",
					},
					"total_bags": map[string]any{
						"type":        "integer",
						"description": "Total checked bags requested across the reservation.",
					},
					"event_type": map[string]any{
						"type":        "string",
						"description": "For compensation: 'cancelled' ($100/pax) or 'delayed' ($50/pax).",
					},
					"amount_needed": map[string]any{
						"type":        "number",
						"description": "Positive dollar amount required to pay, used to list eligible payment methods from user profile.",
					},
					"for_modification": map[string]any{
						"type":        "boolean",
						"description": "Set true for airline flight/baggage modifications (excludes travel certificates which are only valid for new bookings).",
					},
					"product_id": map[string]any{
						"type":        "string",
						"description": "For find_variant: retail product_id previously fetched via get_product_details.",
					},
					"options": map[string]any{
						"type":        "object",
						"description": "For find_variant: desired key-value product options (e.g. {\"color\":\"blue\",\"size\":\"large\"}).",
					},
				},
				"required": []string{"kind"},
			},
		},
	}
}

func serviceChecklistDef() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "service_checklist",
			Description: "Track multi-order or multi-action customer requests (add/done/list) so no requested modification, cancellation, or return is forgotten.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"op": map[string]any{
						"type":        "string",
						"description": "Operation: 'set' (replace checklist with items), 'done' (mark item ID done), or 'list'.",
					},
					"items": map[string]any{
						"type":        "array",
						"description": "Checklist items when op='set'.",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id":     map[string]any{"type": "string", "description": "Short item ID (e.g. '1', '2')."},
								"action": map[string]any{"type": "string", "description": "Concrete action (e.g. 'exchange order #W123 items [A,B]')."},
								"status": map[string]any{"type": "string", "description": "'pending' or 'done'."},
							},
							"required": []string{"id", "action"},
						},
					},
					"done_id": map[string]any{
						"type":        "string",
						"description": "Item ID to mark done when op='done'.",
					},
				},
				"required": []string{"op"},
			},
		},
	}
}

func execPolicyCheck(ledger *Ledger, rawArgs string) string {
	var in struct {
		Action           string  `json:"action"`
		TargetID         string  `json:"target_id"`
		UserID           string  `json:"user_id"`
		Reason           string  `json:"reason"`
		NewCabin         string  `json:"new_cabin"`
		PaymentID        string  `json:"payment_id"`
		AmountNeeded     float64 `json:"amount_needed"`
		AirlineCancelled bool    `json:"airline_cancelled"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &in); err != nil {
		return fmt.Sprintf(`{"allowed":false,"violations":["invalid args: %v"]}`, err)
	}

	violations := []string{}
	notes := []string{}
	action := strings.TrimSpace(in.Action)
	ledger.PolicyChecked[action+":"+in.TargetID] = true

	// Resolve user from ledger if available.
	var user *UserRecord
	if in.UserID != "" {
		user = ledger.Users[in.UserID]
	} else if len(ledger.Users) == 1 {
		for _, u := range ledger.Users {
			user = u
		}
	}

	// ---- Airline deterministic checks ----
	switch action {
	case "cancel_reservation":
		res, ok := ledger.Reservations[in.TargetID]
		if !ok {
			violations = append(violations, "reservation details not yet fetched; call get_reservation_details first")
		} else {
			within24, parsed := Within24HoursOfAirlineNow(res.CreatedAt)
			isBusiness := res.Cabin == "business"
			reasonLower := strings.ToLower(in.Reason)
			hasInsCovered := res.Insurance == "yes" && (strings.Contains(reasonLower, "health") || strings.Contains(reasonLower, "sick") || strings.Contains(reasonLower, "medical") || strings.Contains(reasonLower, "weather") || strings.Contains(reasonLower, "storm"))
			airlineCancelled := in.AirlineCancelled || strings.Contains(reasonLower, "airline") || strings.Contains(reasonLower, "cancel")

			if parsed {
				notes = append(notes, fmt.Sprintf("created_at=%s within_24h_of_2024-05-15_15:00=%v", res.CreatedAt, within24))
			}
			notes = append(notes, fmt.Sprintf("cabin=%s insurance=%s", res.Cabin, res.Insurance))

			if !within24 && !isBusiness && !hasInsCovered && !airlineCancelled {
				violations = append(violations, fmt.Sprintf("NOT YET ELIGIBLE FOR CANCELLATION: >24h, cabin=%s (not business), insurance=%s. IMPORTANT: get_reservation_details does NOT show live flight status — check if any flight in %v was cancelled by the airline first! If airline-cancelled, re-check with airline_cancelled=true; otherwise DENY politely and do NOT call cancel_reservation.", res.Cabin, res.Insurance, res.FlightNumbers))
			}
		}

	case "update_reservation_flights":
		res, ok := ledger.Reservations[in.TargetID]
		if !ok {
			violations = append(violations, "reservation details not yet fetched; call get_reservation_details first")
		} else if res.Cabin == "basic_economy" || res.Cabin == "basic economy" {
			nc := strings.ToLower(strings.TrimSpace(in.NewCabin))
			if nc == "economy" || nc == "business" {
				notes = append(notes, fmt.Sprintf("basic_economy cabin upgrade to %q is ALLOWED via update_reservation_flights (apply across all segments).", nc))
			} else {
				violations = append(violations, "POLICY VIOLATION: basic_economy reservations CANNOT modify flights while staying basic_economy. If upgrading cabin to 'economy' or 'business', pass new_cabin='economy'/'business' (which IS allowed).")
			}
		}

	case "send_certificate":
		if user != nil {
			res := ledger.Reservations[in.TargetID]
			eligible := user.Membership == "silver" || user.Membership == "gold"
			if res != nil && (res.Insurance == "yes" || res.Cabin == "business") {
				eligible = true
			}
			if !eligible {
				violations = append(violations, "COMPENSATION DENIED: regular member with no travel insurance and non-business cabin is NOT eligible for compensation.")
			}
		}

	// ---- Retail deterministic checks ----
	case "cancel_pending_order", "modify_pending_order_address", "modify_pending_order_payment", "modify_pending_order_items":
		if ledger.Domain == "retail" && !ledger.Authenticated {
			violations = append(violations, "AUTHENTICATION REQUIRED: call find_user_id_by_email or find_user_id_by_name_zip before modifying any order.")
		}
		if ord, ok := ledger.Orders[in.TargetID]; !ok {
			violations = append(violations, "order details not yet fetched; call get_order_details first")
		} else {
			if ord.Status != "pending" {
				violations = append(violations, fmt.Sprintf("ORDER STATUS VIOLATION: order %s has status=%q; only 'pending' orders can be cancelled/modified.", ord.OrderID, ord.Status))
			}
			if action == "modify_pending_order_items" && ord.ModifiedOnce {
				violations = append(violations, "ONE-SHOT VIOLATION: modify_pending_order_items was already called on this order.")
			}
		}
		if action == "cancel_pending_order" && in.Reason != "" {
			r := strings.ToLower(strings.TrimSpace(in.Reason))
			if r != "no longer needed" && r != "ordered by mistake" {
				violations = append(violations, fmt.Sprintf("INVALID CANCEL REASON %q: only 'no longer needed' or 'ordered by mistake' are allowed.", in.Reason))
			}
		}

	case "return_delivered_order_items", "exchange_delivered_order_items":
		if ledger.Domain == "retail" && !ledger.Authenticated {
			violations = append(violations, "AUTHENTICATION REQUIRED: call find_user_id_by_email or find_user_id_by_name_zip before returning/exchanging any order.")
		}
		if ord, ok := ledger.Orders[in.TargetID]; !ok {
			violations = append(violations, "order details not yet fetched; call get_order_details first")
		} else {
			if ord.Status != "delivered" {
				violations = append(violations, fmt.Sprintf("ORDER STATUS VIOLATION: order %s has status=%q; only 'delivered' orders can be returned/exchanged.", ord.OrderID, ord.Status))
			}
			if action == "exchange_delivered_order_items" && ord.ModifiedOnce {
				violations = append(violations, "ONE-SHOT VIOLATION: exchange_delivered_order_items was already called on this order.")
			}
		}
	}

	// Payment balance & eligibility check whenever user is known.
	isAirlineMod := action == "update_reservation_flights" || action == "update_reservation_baggages"
	availablePayments := []string{}
	if user != nil {
		var ids []string
		for id := range user.PaymentMethods {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			pm := user.PaymentMethods[id]
			if isAirlineMod && pm.Source == "certificate" {
				// Airline Policy: travel certificates CANNOT be used for flight/baggage modifications.
				continue
			}
			if pm.Source == "gift_card" || pm.Source == "certificate" {
				availablePayments = append(availablePayments, fmt.Sprintf("%s (%s, balance=$%.2f)", pm.ID, pm.Source, pm.Amount))
			} else {
				availablePayments = append(availablePayments, fmt.Sprintf("%s (%s)", pm.ID, pm.Source))
			}
		}
		if in.PaymentID != "" {
			pm, exists := user.PaymentMethods[in.PaymentID]
			if !exists {
				violations = append(violations, fmt.Sprintf("INVALID PAYMENT METHOD: %q is not in user's profile. Valid methods: %v", in.PaymentID, availablePayments))
			} else if isAirlineMod && pm.Source == "certificate" {
				violations = append(violations, fmt.Sprintf("POLICY VIOLATION: %s is a travel certificate and CANNOT be used for modifications. Use a gift_card or credit_card from: %v", pm.ID, availablePayments))
			} else if pm.Source == "gift_card" && in.AmountNeeded > 0 && pm.Amount+0.001 < in.AmountNeeded {
				violations = append(violations, fmt.Sprintf("INSUFFICIENT GIFT CARD BALANCE: %s has $%.2f < required $%.2f. Pick another payment method from: %v", pm.ID, pm.Amount, in.AmountNeeded, availablePayments))
			}
		}
	}

	resp := map[string]any{
		"allowed":            len(violations) == 0,
		"action":             action,
		"target_id":          in.TargetID,
		"violations":         violations,
		"notes":              notes,
		"available_payments": availablePayments,
		"reminder":           "Ensure you have listed exact details and received explicit user confirmation ('yes') before calling the write tool.",
	}
	b, _ := json.Marshal(resp)
	return string(b)
}

func execCalcServiceMath(ledger *Ledger, rawArgs string) string {
	var in struct {
		Kind            string         `json:"kind"`
		UserID          string         `json:"user_id"`
		Membership      string         `json:"membership"`
		Cabin           string         `json:"cabin"`
		Passengers      int            `json:"passengers"`
		TotalBags       int            `json:"total_bags"`
		EventType       string         `json:"event_type"`
		AmountNeeded    float64        `json:"amount_needed"`
		ForModification bool           `json:"for_modification"`
		ProductID       string         `json:"product_id"`
		Options         map[string]any `json:"options"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &in); err != nil {
		return fmt.Sprintf(`{"error":"invalid args: %v"}`, err)
	}

	var user *UserRecord
	if in.UserID != "" {
		user = ledger.Users[in.UserID]
	} else if len(ledger.Users) == 1 {
		for _, u := range ledger.Users {
			user = u
		}
	}
	if in.Membership == "" && user != nil {
		in.Membership = user.Membership
	}

	out := map[string]any{"kind": in.Kind}
	switch strings.ToLower(strings.TrimSpace(in.Kind)) {
	case "baggage":
		pax := in.Passengers
		if pax <= 0 {
			pax = 1
		}
		perPax := FreeBagsPerPassenger(in.Membership, in.Cabin)
		totalFree := perPax * pax
		nonFree := in.TotalBags - totalFree
		if nonFree < 0 {
			nonFree = 0
		}
		out["membership"] = in.Membership
		out["cabin"] = in.Cabin
		out["passengers"] = pax
		out["free_bags_per_passenger"] = perPax
		out["total_free_bags"] = totalFree
		out["nonfree_baggages"] = nonFree
		out["extra_baggage_fee_usd"] = nonFree * 50
		in.ForModification = true
		if in.AmountNeeded == 0 && nonFree > 0 {
			in.AmountNeeded = float64(nonFree * 50)
		}

	case "compensation":
		pax := in.Passengers
		if pax <= 0 {
			pax = 1
		}
		rate := 0
		ev := strings.ToLower(strings.TrimSpace(in.EventType))
		if strings.Contains(ev, "cancel") {
			rate = 100
		} else if strings.Contains(ev, "delay") {
			rate = 50
		}
		out["passengers"] = pax
		out["rate_per_passenger_usd"] = rate
		out["total_certificate_usd"] = pax * rate

	case "find_variant":
		prod, ok := ledger.Products[in.ProductID]
		if !ok {
			out["error"] = fmt.Sprintf("product %q not in ledger; call get_product_details first", in.ProductID)
		} else {
			want := make(map[string]string, len(in.Options))
			for k, v := range in.Options {
				want[strings.ToLower(strings.TrimSpace(k))] = strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", v)))
			}
			var matches []ProductVariant
			for _, pv := range prod.Variants {
				if !pv.Available {
					continue
				}
				allMatch := true
				for wk, wv := range want {
					if pv.Options[wk] != wv {
						allMatch = false
						break
					}
				}
				if allMatch {
					matches = append(matches, pv)
				}
			}
			sort.Slice(matches, func(i, j int) bool { return matches[i].ItemID < matches[j].ItemID })
			out["product_id"] = prod.ProductID
			out["product_name"] = prod.Name
			out["matches"] = matches
			out["match_count"] = len(matches)
		}
	}

	// Attach eligible payment methods whenever user is known and payment check is relevant.
	if user != nil && (in.AmountNeeded > 0 || in.Kind == "payment_check" || in.Kind == "baggage") {
		eligible := []string{}
		insufficient := []string{}
		var ids []string
		for id := range user.PaymentMethods {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			pm := user.PaymentMethods[id]
			if in.ForModification && pm.Source == "certificate" {
				continue
			}
			if pm.Source == "gift_card" {
				if pm.Amount+0.001 >= in.AmountNeeded {
					eligible = append(eligible, fmt.Sprintf("%s (gift_card, balance=$%.2f)", pm.ID, pm.Amount))
				} else {
					insufficient = append(insufficient, fmt.Sprintf("%s (gift_card, balance=$%.2f < $%.2f)", pm.ID, pm.Amount, in.AmountNeeded))
				}
			} else if pm.Source == "certificate" {
				eligible = append(eligible, fmt.Sprintf("%s (certificate, amount=$%.2f, non-refundable remainder)", pm.ID, pm.Amount))
			} else {
				eligible = append(eligible, fmt.Sprintf("%s (%s)", pm.ID, pm.Source))
			}
		}
		out["amount_needed"] = in.AmountNeeded
		out["eligible_payment_methods"] = eligible
		out["insufficient_gift_cards"] = insufficient
	}

	b, _ := json.Marshal(out)
	return string(b)
}

func execServiceChecklist(ledger *Ledger, rawArgs string) string {
	var in struct {
		Op     string          `json:"op"`
		Items  []ChecklistItem `json:"items"`
		DoneID string          `json:"done_id"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &in); err != nil {
		return fmt.Sprintf(`{"error":"invalid args: %v"}`, err)
	}
	switch strings.ToLower(strings.TrimSpace(in.Op)) {
	case "set":
		ledger.Checklist = nil
		for _, it := range in.Items {
			if it.Status == "" {
				it.Status = "pending"
			}
			ledger.Checklist = append(ledger.Checklist, it)
		}
	case "done":
		for i := range ledger.Checklist {
			if ledger.Checklist[i].ID == in.DoneID {
				ledger.Checklist[i].Status = "done"
			}
		}
	}
	pending := 0
	for _, it := range ledger.Checklist {
		if it.Status != "done" {
			pending++
		}
	}
	b, _ := json.Marshal(map[string]any{
		"items":         ledger.Checklist,
		"pending_count": pending,
	})
	return string(b)
}

func rankOptionsDef() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "rank_options",
			Description: "General-purpose deterministic filter & sort tool for any list of candidate options (e.g. flight itineraries by total_price or departure time, product variants by price, plans by cost). Always use when the user asks for the 'cheapest', 'most expensive', 'earliest', or 'latest' option among 3+ candidates.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"items": map[string]any{
						"type":        "array",
						"description": "List of candidate option objects to filter and rank (each object should include an identifier/label and the sort_by field).",
						"items": map[string]any{
							"type": "object",
						},
					},
					"sort_by": map[string]any{
						"type":        "string",
						"description": "Field name to sort by (supports numeric values like 'price'/'total_price' and lexicographic strings like 'departure_time').",
					},
					"order": map[string]any{
						"type":        "string",
						"description": "Sort direction: 'asc' (default, cheapest/earliest first) or 'desc' (highest/latest first).",
					},
					"filters": map[string]any{
						"type":        "object",
						"description": "Optional exact-match key-value filters applied before sorting (e.g. {\"available\": true}).",
					},
					"top_k": map[string]any{
						"type":        "integer",
						"description": "Maximum number of top-ranked items to return (default 5).",
					},
				},
				"required": []string{"items", "sort_by"},
			},
		},
	}
}

func execRankOptions(rawArgs string) string {
	var in struct {
		Items   []map[string]any `json:"items"`
		SortBy  string           `json:"sort_by"`
		Order   string           `json:"order"`
		Filters map[string]any   `json:"filters"`
		TopK    int              `json:"top_k"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &in); err != nil {
		return fmt.Sprintf(`{"error":"invalid args: %v"}`, err)
	}
	if len(in.Items) == 0 {
		return `{"error":"items must be non-empty"}`
	}
	if in.TopK <= 0 {
		in.TopK = 5
	}
	desc := strings.EqualFold(strings.TrimSpace(in.Order), "desc")

	// 1. Apply optional exact-match filters (case-insensitive for strings).
	filtered := make([]map[string]any, 0, len(in.Items))
	for _, item := range in.Items {
		keep := true
		for fk, fv := range in.Filters {
			iv, exists := item[fk]
			if !exists {
				keep = false
				break
			}
			if !strings.EqualFold(strings.TrimSpace(fmt.Sprintf("%v", iv)), strings.TrimSpace(fmt.Sprintf("%v", fv))) {
				keep = false
				break
			}
		}
		if keep {
			filtered = append(filtered, item)
		}
	}

	// 2. Deterministic stable sort (numeric comparison when both values are numbers, else lexicographic).
	sort.SliceStable(filtered, func(i, j int) bool {
		vi, okI := toFloat(filtered[i][in.SortBy])
		vj, okJ := toFloat(filtered[j][in.SortBy])
		if okI && okJ {
			if desc {
				return vi > vj
			}
			return vi < vj
		}
		si := strings.ToLower(fmt.Sprintf("%v", filtered[i][in.SortBy]))
		sj := strings.ToLower(fmt.Sprintf("%v", filtered[j][in.SortBy]))
		if desc {
			return si > sj
		}
		return si < sj
	})

	limit := len(filtered)
	if limit > in.TopK {
		limit = in.TopK
	}
	ranked := make([]map[string]any, 0, limit)
	for i := 0; i < limit; i++ {
		cp := make(map[string]any, len(filtered[i])+1)
		for k, v := range filtered[i] {
			cp[k] = v
		}
		cp["_rank"] = i + 1
		ranked = append(ranked, cp)
	}

	b, _ := json.Marshal(map[string]any{
		"sort_by":        in.SortBy,
		"order":          map[bool]string{true: "desc", false: "asc"}[desc],
		"matched_count":  len(filtered),
		"returned_count": len(ranked),
		"best":           firstOrNil(ranked),
		"ranked":         ranked,
	})
	return string(b)
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func firstOrNil(items []map[string]any) any {
	if len(items) == 0 {
		return nil
	}
	return items[0]
}
