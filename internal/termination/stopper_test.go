package termination

import (
	"testing"
	"time"
)

func TestFixedStepStopper(t *testing.T) {
	s, err := NewFromMode("fixed", Config{MaxSteps: 3})
	if err != nil {
		t.Fatal(err)
	}
	if d := s.Evaluate(TurnSignal{Step: 2}); d.Kind != Continue {
		t.Fatalf("expected Continue at step 2, got %+v", d)
	}
	if d := s.Evaluate(TurnSignal{Step: 3}); d.Kind != Stop || d.Reason != "max_steps_reached" {
		t.Fatalf("expected Stop at step 3, got %+v", d)
	}
}

func TestBudgetStopperConvergenceRampAndCostCap(t *testing.T) {
	s := NewBudgetStopper(Config{MaxSteps: 100, MaxCostUSD: 0.10, MaxDuration: 10 * time.Minute})

	// 50% -> Continue
	if d := s.Evaluate(TurnSignal{Step: 10, EstimatedCostUSD: 0.05}); d.Kind != Continue {
		t.Fatalf("expected Continue at 50%%, got %+v", d)
	}
	// 75% -> Nudge 70%
	if d := s.Evaluate(TurnSignal{Step: 15, EstimatedCostUSD: 0.075}); d.Kind != Nudge || d.Reason != "budget_ramp_70" {
		t.Fatalf("expected budget_ramp_70 nudge, got %+v", d)
	}
	// 92% -> Nudge 90%
	if d := s.Evaluate(TurnSignal{Step: 20, EstimatedCostUSD: 0.092}); d.Kind != Nudge || d.Reason != "budget_ramp_90" {
		t.Fatalf("expected budget_ramp_90 nudge, got %+v", d)
	}
	// 100% -> Stop cost_budget_exceeded
	if d := s.Evaluate(TurnSignal{Step: 21, EstimatedCostUSD: 0.101}); d.Kind != Stop || d.Reason != "cost_budget_exceeded" {
		t.Fatalf("expected cost_budget_exceeded stop, got %+v", d)
	}
}

func TestAdaptiveStopperProgressResetAndEarlyStop(t *testing.T) {
	s := NewAdaptiveStopper(Config{
		MaxSteps:          100,
		MaxCostUSD:        0.50,
		StagnationNudgeAt: 4,
		StagnationStopAt:  8,
	})

	// 3 read-only turns -> Continue
	for i := 1; i <= 3; i++ {
		if d := s.Evaluate(TurnSignal{Step: i, NovelAction: true}); d.Kind != Continue {
			t.Fatalf("step %d expected Continue, got %+v", i, d)
		}
	}
	// 4th read-only turn -> Nudge
	if d := s.Evaluate(TurnSignal{Step: 4, NovelAction: true}); d.Kind != Nudge || d.Reason != "stagnation_nudge" {
		t.Fatalf("step 4 expected stagnation_nudge, got %+v", d)
	}
	// 5th turn mutates workspace -> resets streak!
	if d := s.Evaluate(TurnSignal{Step: 5, TurnMutated: true, NovelAction: true}); d.Kind != Continue {
		t.Fatalf("step 5 mutated expected Continue, got %+v", d)
	}

	// Now simulate thrashing (repeated non-novel calls = +2 each): 4 turns hits StagnationStopAt=8 -> early Stop!
	var last Decision
	for i := 6; i <= 9; i++ {
		last = s.Evaluate(TurnSignal{Step: i, NovelAction: false, LoopBlocked: true})
	}
	if last.Kind != Stop || last.Reason != "stagnation_stop" {
		t.Fatalf("expected early stagnation_stop after thrashing, got %+v", last)
	}
}
