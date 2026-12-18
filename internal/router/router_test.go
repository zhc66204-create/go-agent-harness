package router

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClassifyTaskAndAutoInit(t *testing.T) {
	// Simple CLI task -> fast model
	rFast, err := New(Config{Mode: ModeAuto}, "Fix the nginx access log format in /etc/nginx/nginx.conf and reload nginx.")
	if err != nil {
		t.Fatal(err)
	}
	if rFast.CurrentModel() != "deepseek-chat" {
		t.Fatalf("expected fast model for simple nginx task, got %s (assess=%+v)", rFast.CurrentModel(), rFast.InitialAssessment())
	}

	// Complex symbolic math task -> reasoner from step 0
	rMath, err := New(Config{Mode: ModeAuto}, "expand_func(polylog(2, z)) in sympy fails AssertionError on symbolic expansion.")
	if err != nil {
		t.Fatal(err)
	}
	if rMath.CurrentModel() != "deepseek-reasoner" {
		t.Fatalf("expected deepseek-reasoner for sympy polylog task, got %s (assess=%+v)", rMath.CurrentModel(), rMath.InitialAssessment())
	}

	// Complex Django migration task -> reasoner from step 0
	rDjango, err := New(Config{Mode: ModeAuto}, "RenameIndex() migration crashes when reverse operation runs with traceback on index_together.")
	if err != nil {
		t.Fatal(err)
	}
	if rDjango.CurrentModel() != "deepseek-reasoner" {
		t.Fatalf("expected deepseek-reasoner for Django RenameIndex migration task, got %s (assess=%+v)", rDjango.CurrentModel(), rDjango.InitialAssessment())
	}
}

func TestAutoEscalationAndLiveFileHotSwap(t *testing.T) {
	overridePath := filepath.Join(t.TempDir(), "model.override")
	r, err := New(Config{
		Mode:            ModeAuto,
		FastModel:       "deepseek-chat",
		ReasonModel:     "deepseek-reasoner",
		OverrideFile:    overridePath,
		EscalateOnNudge: true,
	}, "Write a simple shell script to count lines.")
	if err != nil {
		t.Fatal(err)
	}
	if r.CurrentModel() != "deepseek-chat" {
		t.Fatalf("expected initial fast model, got %s", r.CurrentModel())
	}

	// Auto-escalate on stagnation nudge
	dec := r.EvaluateEscalation(EscalationSignal{Step: 12, StagnationNudged: true})
	if !dec.Switched || dec.Model != "deepseek-reasoner" {
		t.Fatalf("expected hot-swap to deepseek-reasoner on nudge, got %+v", dec)
	}

	// External live hot-swap back to fast model via override file
	if err := os.WriteFile(overridePath, []byte("fast\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dec2 := r.CheckHotOverride(15)
	if !dec2.Switched || dec2.Model != "deepseek-chat" {
		t.Fatalf("expected hot-swap back to deepseek-chat via override file, got %+v", dec2)
	}

	// Re-checking unchanged override file should NOT switch again
	dec3 := r.CheckHotOverride(16)
	if dec3.Switched {
		t.Fatalf("expected no switch on unchanged override file, got %+v", dec3)
	}

	if len(r.Switches()) != 3 {
		t.Fatalf("expected 3 switch events (init + escalate + file), got %d: %+v", len(r.Switches()), r.Switches())
	}
}
