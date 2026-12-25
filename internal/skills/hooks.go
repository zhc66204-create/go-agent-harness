package skills

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"go-agent-harness/internal/llm"
)

// HookInjection represents a single runtime meta-skill silently injected by the harness
// in response to a domain-agnostic execution signal (zero extra tools).
type HookInjection struct {
	Name   string
	Reason string
	Body   string
}

// HookEngine evaluates runtime conversation/tool signals and fires each domain-agnostic
// meta-skill at most once per session at the exact turn it becomes relevant.
//
// Hook v3 (derived strictly from train-split trace audits):
//   - composite-request-decomposition: multi-intent user turns -> checklist & dependency order.
//   - multi-constraint-selection: multi-candidate tool outputs -> strict hard-constraint & fallback matching.
//   - pre-escalation-audit: intercepts premature transfer/escalation ONCE if read-only diagnostic tools
//     remain unused OR tool outputs contain uninvestigated inactive/disabled/false state flags.
type HookEngine struct {
	readOnlyTools []string
	calledTools   map[string]bool
	inactiveFlags map[string]string // field_name -> value (e.g. "roaming_enabled": "false")
	fired         map[string]bool
}

var (
	// Matches alphanumeric entity/order/account identifiers containing at least one digit (e.g. #W12345, ABC123, 987654).
	entityIDRe = regexp.MustCompile(`(?i)\b#?[a-z]{0,4}\d[a-z0-9\-]{3,}\b`)

	// Domain-agnostic multi-intent connectors in user messages.
	multiIntentConnectors = []string{
		" and also ", " also ", " as well as ", " plus ", " additionally ",
		" besides ", " another ", " both ", " then ", "; ", " furthermore ",
		" on top of that", " second,", " secondly", " 2.", " 2)",
	}

	// Domain-agnostic action verbs indicating user intent to change/act on state.
	actionVerbs = []string{
		"change", "modify", "cancel", "return", "exchange", "update",
		"upgrade", "downgrade", "add", "remove", "switch", "transfer",
		"book", "reset", "enable", "disable", "refund", "pay", "fix",
		"suspend", "resume", "replace",
	}

	// Domain-agnostic tokens identifying state-mutating tools from their schema names.
	mutatingToolTokens = []string{
		"update", "modify", "cancel", "delete", "remove", "create",
		"book", "exchange", "return", "reset", "toggle",
		"enable", "disable", "pay", "refund", "send", "set_", "change",
		"add_", "resume", "suspend", "refuel", "purchase", "apply",
		"grant", "revoke", "reboot", "reseat",
	}

	// Domain-agnostic tokens identifying human-escalation / transfer tools.
	escalationToolTokens = []string{
		"transfer", "escalate", "handoff", "hand_off",
	}

	// Domain-agnostic utility tools that are not diagnostic/entity lookups.
	utilityToolNames = map[string]bool{
		"calculate": true,
		"think":     true,
	}

	// Domain-agnostic inactive/disabled string values tracked from tool JSON outputs.
	inactiveStateValues = map[string]bool{
		"disabled":  true,
		"off":       true,
		"inactive":  true,
		"suspended": true,
		"blocked":   true,
		"locked":    true,
	}

	// Ignore generic catalog/stock booleans that are not account/service capability flags.
	ignoredFlagKeys = map[string]bool{
		"available": true,
		"in_stock":  true,
		"is_error":  true,
		"success":   true,
	}
)

// NewHookEngine initializes an event-driven meta-skill engine from the session's tool schemas.
// It inspects only generic tool naming patterns and never references domain-specific APIs.
func NewHookEngine(tools []llm.ToolDef) *HookEngine {
	var ro []string
	seen := make(map[string]bool)
	for _, t := range tools {
		name := strings.TrimSpace(t.Function.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if isReadOnlyLookupTool(name) {
			ro = append(ro, name)
		}
	}
	sort.Strings(ro)
	return &HookEngine{
		readOnlyTools: ro,
		calledTools:   make(map[string]bool),
		inactiveFlags: make(map[string]string),
		fired:         make(map[string]bool),
	}
}

func isMutatingToolName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, tok := range mutatingToolTokens {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

func isEscalationToolName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, tok := range escalationToolTokens {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

func isReadOnlyLookupTool(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if utilityToolNames[lower] || isEscalationToolName(lower) || isMutatingToolName(lower) {
		return false
	}
	return true
}

// RecordToolCalls records executed external tool names so pre-escalation-audit knows what was already checked.
func (h *HookEngine) RecordToolCalls(calls []llm.ToolCall) {
	if h == nil {
		return
	}
	for _, tc := range calls {
		if name := strings.TrimSpace(tc.Function.Name); name != "" {
			h.calledTools[name] = true
		}
	}
}

// OnUserMessage inspects an incoming user turn for composite / multi-intent signals.
func (h *HookEngine) OnUserMessage(content string) *HookInjection {
	if h == nil || h.fired["composite-request-decomposition"] {
		return nil
	}
	trimmed := strings.TrimSpace(content)
	if len(trimmed) < 60 {
		return nil
	}
	lower := " " + strings.ToLower(trimmed) + " "

	// Signal 1: multiple distinct entity IDs referenced in one message.
	rawIDs := entityIDRe.FindAllString(trimmed, -1)
	uniqueIDs := make(map[string]struct{}, len(rawIDs))
	for _, id := range rawIDs {
		uniqueIDs[strings.ToUpper(id)] = struct{}{}
	}

	// Signal 2: multi-intent connectors.
	connHits := 0
	for _, c := range multiIntentConnectors {
		if strings.Contains(lower, c) {
			connHits++
		}
	}

	// Signal 3: multiple distinct action verbs.
	verbHits := 0
	for _, v := range actionVerbs {
		if strings.Contains(lower, " "+v+" ") || strings.Contains(lower, " "+v+"s ") || strings.Contains(lower, " "+v+"ing ") {
			verbHits++
		}
	}

	reason := ""
	switch {
	case len(uniqueIDs) >= 2 && verbHits >= 1:
		reason = "multiple_entity_ids"
	case len(trimmed) >= 120 && connHits >= 1 && verbHits >= 2:
		reason = "multi_intent_connectors"
	case verbHits >= 3 && len(trimmed) >= 100:
		reason = "multiple_action_verbs"
	}
	if reason == "" {
		return nil
	}

	h.fired["composite-request-decomposition"] = true
	return &HookInjection{
		Name:   "composite-request-decomposition",
		Reason: reason,
		Body: `[SKILL: composite-request-decomposition]
This request appears to contain multiple sub-intents:
1. Break all requested items into an explicit internal checklist so no sub-request is dropped.
2. Order actions by dependency and reversibility: run read-only lookups first, and execute irreversible or state-locking mutations last.
3. Before finishing, verify every sub-request has been completed or its policy-based denial has been clearly explained.`,
	}
}

// OnToolOutput inspects a tool result (domain-agnostically via JSON structure), tracks any
// inactive/disabled state flags for pre-escalation auditing, and returns at most one relevant
// meta-skill injection for this turn.
func (h *HookEngine) OnToolOutput(toolName, content string) *HookInjection {
	if h == nil {
		return nil
	}
	trimmed := strings.TrimSpace(content)
	if trimmed == "" || (!strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[")) {
		return nil
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "error") || strings.Contains(lower, `"error":`) {
		return nil
	}

	// Track domain-agnostic inactive/disabled state flags from single-entity JSON objects.
	h.recordInactiveFlags(trimmed)

	// Multi-option candidate set returned -> multi-constraint-selection.
	if !h.fired["multi-constraint-selection"] && isMultiCandidateJSON(trimmed) {
		h.fired["multi-constraint-selection"] = true
		return &HookInjection{
			Name:   "multi-constraint-selection",
			Reason: "multi_candidate_tool_output:" + toolName,
			Body: `[SKILL: multi-constraint-selection]
Multiple candidate options were returned:
1. Evaluate the full candidate set against ALL of the user's hard constraints and explicit fallback preferences — do not anchor on prior defaults the user did not require.
2. If an exact match for the user's primary request or explicit fallback exists, select or confirm that match directly; do NOT proactively steer the user toward out-of-spec alternatives.
3. Only when multiple valid candidates tie or no exact match exists, compare the valid options objectively on the user's stated criteria.`,
		}
	}

	return nil
}

// recordInactiveFlags scans a JSON object (shallowly) for boolean false or disabled/off/suspended
// status fields, and clears a flag if a subsequent tool output reports it active/true.
func (h *HookEngine) recordInactiveFlags(raw string) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return
	}
	for k, v := range obj {
		lk := strings.ToLower(strings.TrimSpace(k))
		if ignoredFlagKeys[lk] {
			continue
		}
		switch val := v.(type) {
		case bool:
			if !val {
				h.inactiveFlags[k] = "false"
			} else {
				delete(h.inactiveFlags, k)
			}
		case string:
			lv := strings.ToLower(strings.TrimSpace(val))
			if inactiveStateValues[lv] {
				h.inactiveFlags[k] = val
			} else if lv == "active" || lv == "enabled" || lv == "on" {
				delete(h.inactiveFlags, k)
			}
		}
	}
}

// OnBeforeToolCalls intercepts premature escalation/transfer attempts ONCE per session when
// read-only diagnostic tools remain uncalled OR tool outputs reported inactive/disabled state flags.
// Zero overhead on normal tool calls.
func (h *HookEngine) OnBeforeToolCalls(calls []llm.ToolCall) *HookInjection {
	if h == nil || h.fired["pre-escalation-audit"] || len(calls) == 0 {
		return nil
	}
	escalationTool := ""
	for _, tc := range calls {
		if isEscalationToolName(tc.Function.Name) {
			escalationTool = tc.Function.Name
			break
		}
	}
	if escalationTool == "" {
		return nil
	}

	var uncalled []string
	for _, ro := range h.readOnlyTools {
		if !h.calledTools[ro] {
			uncalled = append(uncalled, ro)
		}
	}
	var flags []string
	for k, v := range h.inactiveFlags {
		flags = append(flags, fmt.Sprintf("%s=%s", k, v))
	}
	sort.Strings(flags)

	if len(uncalled) == 0 && len(flags) == 0 {
		return nil
	}

	h.fired["pre-escalation-audit"] = true
	var sb strings.Builder
	fmt.Fprintf(&sb, "[SKILL: pre-escalation-audit]\nBefore calling %s to escalate to a human agent, verify you have not missed any self-service diagnostic, account-side flag, or unasked user context.\n", escalationTool)
	if len(uncalled) > 0 {
		fmt.Fprintf(&sb, "- Read-only lookup tools not yet called: %s\n", strings.Join(uncalled, ", "))
	}
	if len(flags) > 0 {
		fmt.Fprintf(&sb, "- Inactive/disabled state flags observed in tool outputs: %s\n", strings.Join(flags, ", "))
	}
	sb.WriteString("1. Check whether any uncalled lookup tool OR any inactive/disabled flag above could explain why the issue persists.\n")
	sb.WriteString("2. Check whether an unasked user/environmental condition (such as location, external setting, or context the user hasn't volunteered) could make one of those disabled flags the root cause — if so, ask the user or enable/fix it instead of transferring.\n")
	fmt.Fprintf(&sb, "3. Only if all relevant checks are genuinely exhausted or policy explicitly requires human escalation, proceed with %s.", escalationTool)

	return &HookInjection{
		Name:   "pre-escalation-audit",
		Reason: fmt.Sprintf("before_%s:uncalled_reads=%d,inactive_flags=%d", escalationTool, len(uncalled), len(flags)),
		Body:   sb.String(),
	}
}

// isMultiCandidateJSON detects whether a JSON payload contains >= 2 structured candidate objects
// (either as a top-level array of objects, a nested array of >= 2 objects, or a map of >= 3 sibling objects).
func isMultiCandidateJSON(raw string) bool {
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return false
	}
	switch v := parsed.(type) {
	case []any:
		return countObjectItems(v) >= 2
	case map[string]any:
		objVals := 0
		for _, val := range v {
			switch inner := val.(type) {
			case []any:
				if countObjectItems(inner) >= 2 {
					return true
				}
			case map[string]any:
				if len(inner) >= 2 {
					objVals++
				}
			}
		}
		if objVals >= 3 {
			return true
		}
	}
	return false
}

func countObjectItems(arr []any) int {
	n := 0
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok && len(m) >= 2 {
			n++
		}
	}
	return n
}
