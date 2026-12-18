package router

import (
	"fmt"
	"os"
	"strings"
	"sync"
)

// Mode controls how the ModelRouter selects and hot-swaps models during an agent run.
//   - "fixed":         always use FastModel (no reasoning, no hot-swap)
//   - "always-reason": always use ReasonModel from step 1
//   - "auto":          classify task complexity at step 0, and hot-swap mid-run on stagnation/errors or override file
type Mode string

const (
	ModeFixed        Mode = "fixed"
	ModeAlwaysReason Mode = "always-reason"
	ModeAuto         Mode = "auto"
)

// Config configures the dynamic model router.
type Config struct {
	Mode              Mode   // "fixed" | "always-reason" | "auto"
	FastModel         string // default: "deepseek-chat"
	ReasonModel       string // default: "deepseek-reasoner"
	OverrideFile      string // optional file path polled every step for live external hot-swap
	EscalateOnNudge   bool   // auto hot-swap to ReasonModel when stagnation_nudge fires (default true in auto mode)
	EscalateLoopHits  int    // auto hot-swap to ReasonModel when cumulative loop breaker hits reach this (default 2)
	ComplexityThresh  int    // task classification score threshold to start directly in ReasonModel (default 3)
}

// RouteDecision describes the active model for the current step and whether a switch just happened.
type RouteDecision struct {
	Model    string
	Switched bool
	From     string
	Reason   string
}

// SwitchEvent records a model selection or mid-run hot-swap for tracing and summary reporting.
type SwitchEvent struct {
	Step   int    `json:"step"`
	From   string `json:"from,omitempty"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// TaskAssessment holds the heuristic classification of a task instruction.
type TaskAssessment struct {
	Score       int
	UseReasoner bool
	Signals     []string
}

// Router manages selectable models, task-aware initial routing, and thread-safe runtime hot-swapping.
type Router struct {
	mu               sync.RWMutex
	cfg              Config
	currentModel     string
	lastOverrideText string
	switches         []SwitchEvent
	initialAssess    TaskAssessment
}

// New creates a Router and performs initial task-aware model selection.
func New(cfg Config, task string) (*Router, error) {
	mode := Mode(strings.ToLower(strings.TrimSpace(string(cfg.Mode))))
	if mode == "" {
		mode = ModeAuto
	}
	switch mode {
	case ModeFixed, ModeAlwaysReason, ModeAuto:
	default:
		return nil, fmt.Errorf("unknown model mode %q (expected fixed|always-reason|auto)", cfg.Mode)
	}
	cfg.Mode = mode
	if cfg.FastModel == "" {
		cfg.FastModel = "deepseek-chat"
	}
	if cfg.ReasonModel == "" {
		cfg.ReasonModel = "deepseek-reasoner"
	}
	if cfg.EscalateLoopHits <= 0 {
		cfg.EscalateLoopHits = 2
	}
	if cfg.ComplexityThresh <= 0 {
		cfg.ComplexityThresh = 3
	}

	r := &Router{cfg: cfg}
	assess := ClassifyTask(task, cfg.ComplexityThresh)
	r.initialAssess = assess

	switch mode {
	case ModeFixed:
		r.currentModel = cfg.FastModel
		r.switches = append(r.switches, SwitchEvent{Step: 0, To: cfg.FastModel, Reason: "mode=fixed"})
	case ModeAlwaysReason:
		r.currentModel = cfg.ReasonModel
		r.switches = append(r.switches, SwitchEvent{Step: 0, To: cfg.ReasonModel, Reason: "mode=always-reason"})
	case ModeAuto:
		if assess.UseReasoner {
			r.currentModel = cfg.ReasonModel
			r.switches = append(r.switches, SwitchEvent{
				Step:   0,
				To:     cfg.ReasonModel,
				Reason: fmt.Sprintf("task_classifier(score=%d,signals=%s)", assess.Score, strings.Join(assess.Signals, ",")),
			})
		} else {
			r.currentModel = cfg.FastModel
			r.switches = append(r.switches, SwitchEvent{
				Step:   0,
				To:     cfg.FastModel,
				Reason: fmt.Sprintf("task_classifier_fast(score=%d)", assess.Score),
			})
		}
	}

	return r, nil
}

// ClassifyTask inspects the task prompt to decide whether it warrants starting directly in reasoning mode.
func ClassifyTask(task string, threshold int) TaskAssessment {
	if threshold <= 0 {
		threshold = 3
	}
	lower := strings.ToLower(task)
	score := 0
	var signals []string

	// Strong math / symbolic / algorithmic / concurrency keywords (+2 each)
	strongKeywords := []struct {
		kw    string
		label string
	}{
		{"sympy", "symbolic_math"},
		{"polylog", "special_math"},
		{"integral", "calculus"},
		{"differential", "calculus"},
		{"theorem", "proof"},
		{"proof", "proof"},
		{"deadlock", "concurrency"},
		{"race condition", "concurrency"},
		{"compiler", "compiler"},
		{"type checker", "type_system"},
	}
	for _, item := range strongKeywords {
		if strings.Contains(lower, item.kw) {
			score += 2
			signals = append(signals, item.label)
		}
	}

	// Multi-file architecture / complex bug-fix indicators (+1 each)
	mediumKeywords := []struct {
		kw    string
		label string
	}{
		{"migration", "db_migration"},
		{"renameindex", "schema_migration"},
		{"traceback", "traceback"},
		{"regression", "regression"},
		{"assertionerror", "assertion_failure"},
		{"backward compatibility", "compat"},
		{"backwards", "compat"},
		{"autodetector", "complex_state"},
		{"reversibility", "state_inversion"},
		{"reverse", "state_inversion"},
		{"polynomial", "algebra"},
		{"expansion", "symbolic_expansion"},
	}
	for _, item := range mediumKeywords {
		if strings.Contains(lower, item.kw) {
			score++
			signals = append(signals, item.label)
		}
	}

	// Long issue description with stack traces or multiple code blocks (+1)
	if len(task) >= 1500 && strings.Count(task, "```") >= 2 {
		score++
		signals = append(signals, "long_code_issue")
	}

	return TaskAssessment{
		Score:       score,
		UseReasoner: score >= threshold,
		Signals:     signals,
	}
}

// CurrentModel returns the currently active model name (thread-safe).
func (r *Router) CurrentModel() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.currentModel
}

// InitialAssessment returns the step-0 task classification result.
func (r *Router) InitialAssessment() TaskAssessment {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.initialAssess
}

// Switches returns a copy of all recorded model routing/hot-swap events.
func (r *Router) Switches() []SwitchEvent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SwitchEvent, len(r.switches))
	copy(out, r.switches)
	return out
}

// SetModel performs a thread-safe runtime hot-swap to targetModel.
func (r *Router) SetModel(step int, targetModel, reason string) RouteDecision {
	r.mu.Lock()
	defer r.mu.Unlock()
	targetModel = strings.TrimSpace(targetModel)
	if targetModel == "" || targetModel == r.currentModel {
		return RouteDecision{Model: r.currentModel}
	}
	prev := r.currentModel
	r.currentModel = targetModel
	r.switches = append(r.switches, SwitchEvent{
		Step:   step,
		From:   prev,
		To:     targetModel,
		Reason: reason,
	})
	return RouteDecision{
		Model:    targetModel,
		Switched: true,
		From:     prev,
		Reason:   reason,
	}
}

// CheckHotOverride polls OverrideFile (if configured) before each step so an operator or
// external controller can hot-swap the active model live without restarting the agent.
// File contents can be a model ID ("deepseek-reasoner", "deepseek-chat") or shorthand ("reason", "fast").
func (r *Router) CheckHotOverride(step int) RouteDecision {
	r.mu.RLock()
	overridePath := r.cfg.OverrideFile
	lastText := r.lastOverrideText
	fastModel := r.cfg.FastModel
	reasonModel := r.cfg.ReasonModel
	r.mu.RUnlock()

	if overridePath == "" {
		return RouteDecision{Model: r.CurrentModel()}
	}
	raw, err := os.ReadFile(overridePath)
	if err != nil {
		return RouteDecision{Model: r.CurrentModel()}
	}
	text := strings.TrimSpace(string(raw))
	if text == "" || text == lastText {
		return RouteDecision{Model: r.CurrentModel()}
	}

	target := text
	switch strings.ToLower(text) {
	case "reason", "reasoner", "thinking", "on":
		target = reasonModel
	case "fast", "chat", "off":
		target = fastModel
	}

	r.mu.Lock()
	r.lastOverrideText = text
	r.mu.Unlock()

	return r.SetModel(step, target, "hot_override_file")
}

// EscalationSignal carries runtime feedback from the agent loop to trigger automatic hot-swapping.
type EscalationSignal struct {
	Step              int
	StagnationNudged  bool
	LoopBreakerHits   int
	VerifyGateRejects int
}

// EvaluateEscalation decides whether to hot-swap from FastModel -> ReasonModel mid-run.
func (r *Router) EvaluateEscalation(sig EscalationSignal) RouteDecision {
	r.mu.RLock()
	mode := r.cfg.Mode
	cur := r.currentModel
	reasonModel := r.cfg.ReasonModel
	escalateOnNudge := r.cfg.EscalateOnNudge
	escalateLoops := r.cfg.EscalateLoopHits
	r.mu.RUnlock()

	if mode != ModeAuto || cur == reasonModel {
		return RouteDecision{Model: cur}
	}
	if escalateOnNudge && sig.StagnationNudged {
		return r.SetModel(sig.Step, reasonModel, "auto_escalate_stagnation_nudge")
	}
	if sig.LoopBreakerHits >= escalateLoops {
		return r.SetModel(sig.Step, reasonModel, fmt.Sprintf("auto_escalate_loop_hits(%d)", sig.LoopBreakerHits))
	}
	if sig.VerifyGateRejects >= 2 {
		return r.SetModel(sig.Step, reasonModel, fmt.Sprintf("auto_escalate_verify_rejects(%d)", sig.VerifyGateRejects))
	}
	return RouteDecision{Model: cur}
}
