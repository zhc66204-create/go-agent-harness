package termination

import (
	"fmt"
	"strings"
	"time"
)

// DecisionKind is the action the Agent Loop should take after evaluating a turn.
type DecisionKind int

const (
	Continue DecisionKind = iota
	Nudge
	Stop
)

// Decision is returned by Stopper.Evaluate after each agent turn.
type Decision struct {
	Kind   DecisionKind
	Reason string // machine-readable stop/nudge reason (e.g. "max_steps_reached", "cost_budget_exceeded", "stagnation_stop")
	Note   string // human/LLM-facing guidance message when Kind == Nudge
}

// TurnSignal carries per-turn progress and resource telemetry into the Termination Controller.
type TurnSignal struct {
	Step             int
	TotalTokens      int
	EstimatedCostUSD float64
	Elapsed          time.Duration
	TurnMutated      bool
	HadError         bool
	LoopBlocked      bool
	NovelAction      bool // true if at least one tool call in this turn had a never-seen-before signature
}

// Config configures the termination strategies for controlled ablation.
type Config struct {
	MaxSteps          int           // hard step ceiling (default: 40 for fixed, 100 for budget/adaptive)
	MaxTokens         int           // hard total token fuse (default: 800000)
	MaxCostUSD        float64       // hard estimated USD cost fuse (default: 0.25)
	MaxDuration       time.Duration // wall-clock task timeout (used for 70%/90% convergence ramp)
	StagnationNudgeAt int           // consecutive no-progress turns before nudging (default: 6)
	StagnationStopAt  int           // consecutive no-progress turns before early stop (default: 12)
}

// Stopper is the pluggable termination policy interface for Agent Loop ablation.
type Stopper interface {
	Name() string
	Evaluate(sig TurnSignal) Decision
}

// NewFromMode constructs a Stopper from mode: "fixed" | "budget" | "adaptive".
func NewFromMode(mode string, cfg Config) (Stopper, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "fixed":
		if cfg.MaxSteps <= 0 {
			cfg.MaxSteps = 40
		}
		return &FixedStepStopper{MaxSteps: cfg.MaxSteps}, nil
	case "budget":
		return NewBudgetStopper(cfg), nil
	case "", "adaptive":
		return NewAdaptiveStopper(cfg), nil
	default:
		return nil, fmt.Errorf("unknown stop mode %q (expected fixed|budget|adaptive)", mode)
	}
}

// ---- Strategy 1: FixedStepStopper (Naive Baseline) ----

// FixedStepStopper enforces only a hard step limit (no cost/progress awareness, no convergence ramp).
type FixedStepStopper struct {
	MaxSteps int
}

func (s *FixedStepStopper) Name() string { return "fixed" }

func (s *FixedStepStopper) Evaluate(sig TurnSignal) Decision {
	if s.MaxSteps > 0 && sig.Step >= s.MaxSteps {
		return Decision{Kind: Stop, Reason: "max_steps_reached"}
	}
	return Decision{Kind: Continue}
}

// ---- Strategy 2: BudgetStopper (Resource Ceiling + 70%/90% Soft Convergence Ramp) ----

// BudgetStopper replaces tight step caps with real cost/time budgets and two-stage convergence nudges.
type BudgetStopper struct {
	MaxSteps    int
	MaxTokens   int
	MaxCostUSD  float64
	MaxDuration time.Duration

	warned70 bool
	warned90 bool
}

func NewBudgetStopper(cfg Config) *BudgetStopper {
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 100
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 800000
	}
	if cfg.MaxCostUSD <= 0 {
		cfg.MaxCostUSD = 0.25
	}
	return &BudgetStopper{
		MaxSteps:    cfg.MaxSteps,
		MaxTokens:   cfg.MaxTokens,
		MaxCostUSD:  cfg.MaxCostUSD,
		MaxDuration: cfg.MaxDuration,
	}
}

func (s *BudgetStopper) Name() string { return "budget" }

func (s *BudgetStopper) Evaluate(sig TurnSignal) Decision {
	if s.MaxCostUSD > 0 && sig.EstimatedCostUSD >= s.MaxCostUSD {
		return Decision{Kind: Stop, Reason: "cost_budget_exceeded", Note: fmt.Sprintf("cost=$%.4f", sig.EstimatedCostUSD)}
	}
	if s.MaxTokens > 0 && sig.TotalTokens >= s.MaxTokens {
		return Decision{Kind: Stop, Reason: "token_budget_exceeded", Note: fmt.Sprintf("tokens=%d", sig.TotalTokens)}
	}
	if s.MaxSteps > 0 && sig.Step >= s.MaxSteps {
		return Decision{Kind: Stop, Reason: "max_steps_reached"}
	}

	ratio := s.maxUtilizationRatio(sig)
	if !s.warned90 && ratio >= 0.90 {
		s.warned90 = true
		s.warned70 = true
		return Decision{
			Kind:   Nudge,
			Reason: "budget_ramp_90",
			Note:   "[HARNESS BUDGET 90%] Budget is nearly exhausted. Stop exploring immediately, finalize your best patch, run a quick verification check, and call finish.",
		}
	}
	if !s.warned70 && ratio >= 0.70 {
		s.warned70 = true
		return Decision{
			Kind:   Nudge,
			Reason: "budget_ramp_70",
			Note:   "[HARNESS BUDGET 70%] 70% of task budget used. Focus on implementing and testing the root-cause fix rather than broad exploration.",
		}
	}
	return Decision{Kind: Continue}
}

func (s *BudgetStopper) maxUtilizationRatio(sig TurnSignal) float64 {
	var r float64
	if s.MaxSteps > 0 {
		if v := float64(sig.Step) / float64(s.MaxSteps); v > r {
			r = v
		}
	}
	if s.MaxTokens > 0 {
		if v := float64(sig.TotalTokens) / float64(s.MaxTokens); v > r {
			r = v
		}
	}
	if s.MaxCostUSD > 0 {
		if v := sig.EstimatedCostUSD / s.MaxCostUSD; v > r {
			r = v
		}
	}
	if s.MaxDuration > 0 {
		if v := float64(sig.Elapsed) / float64(s.MaxDuration); v > r {
			r = v
		}
	}
	return r
}

// ---- Strategy 3: AdaptiveStopper (Budget + Progress-Based Stagnation Termination) ----

// AdaptiveStopper allows long productive trajectories to run up to the generous resource ceiling,
// while nudging and early-stopping truly stuck/thrashing trajectories.
type AdaptiveStopper struct {
	Budget            *BudgetStopper
	StagnationNudgeAt int
	StagnationStopAt  int

	noProgressStreak int
	nudgesSent       int
}

func NewAdaptiveStopper(cfg Config) *AdaptiveStopper {
	if cfg.StagnationNudgeAt <= 0 {
		cfg.StagnationNudgeAt = 12
	}
	if cfg.StagnationStopAt <= 0 {
		cfg.StagnationStopAt = 28
	}
	return &AdaptiveStopper{
		Budget:            NewBudgetStopper(cfg),
		StagnationNudgeAt: cfg.StagnationNudgeAt,
		StagnationStopAt:  cfg.StagnationStopAt,
	}
}

func (s *AdaptiveStopper) Name() string { return "adaptive" }

func (s *AdaptiveStopper) Evaluate(sig TurnSignal) Decision {
	// 1. Hard resource limits always take priority.
	bDec := s.Budget.Evaluate(sig)
	if bDec.Kind == Stop {
		return bDec
	}

	// 2. Track real progress vs stagnation.
	// Productive turn = modified workspace files without being loop-blocked.
	if sig.TurnMutated && !sig.LoopBlocked {
		s.noProgressStreak = 0
		s.nudgesSent = 0
	} else if sig.LoopBlocked || !sig.NovelAction {
		// Thrashing / repeated commands penalize fast (+3 -> stops in ~9-10 turns).
		s.noProgressStreak += 3
	} else {
		// Novel read-only exploration turn (+1 -> allows up to 28 steps for large-repo investigation).
		s.noProgressStreak++
	}

	// Early-stop truly stuck trajectories after ignoring nudges.
	if s.noProgressStreak >= s.StagnationStopAt {
		return Decision{
			Kind:   Stop,
			Reason: "stagnation_stop",
			Note:   fmt.Sprintf("stopped early after %d consecutive no-progress turns", s.noProgressStreak),
		}
	}

	// Budget convergence nudge takes precedence over stagnation nudge.
	if bDec.Kind == Nudge {
		return bDec
	}

	// First stagnation nudge at threshold (reset streak partially so agent gets a clear window to act).
	if s.noProgressStreak >= s.StagnationNudgeAt && s.nudgesSent == 0 {
		s.nudgesSent++
		return Decision{
			Kind:   Nudge,
			Reason: "stagnation_nudge",
			Note:   fmt.Sprintf("[HARNESS PROGRESS NUDGE] You have spent %d turns without making workspace edits. Stop re-checking unchanged files, commit to a concrete fix, and test it now.", s.noProgressStreak),
		}
	}

	return Decision{Kind: Continue}
}
