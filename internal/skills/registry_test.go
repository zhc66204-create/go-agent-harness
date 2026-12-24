package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltinSkillsLoadMatchAndOverride(t *testing.T) {
	reg, err := NewRegistry("")
	if err != nil {
		t.Fatalf("NewRegistry error: %v", err)
	}
	names := reg.Names()
	if len(names) < 2 {
		t.Fatalf("expected at least 2 builtin skills, got %v", names)
	}

	idx := reg.RenderIndex()
	if !strings.Contains(idx, "`airline-sop`") || !strings.Contains(idx, "`retail-sop`") {
		t.Fatalf("expected both airline-sop and retail-sop in index:\n%s", idx)
	}

	// Auto-match airline policy
	skAir := reg.Match("As an airline agent, handle basic economy reservations, checked bag allowance, and travel certificate compensation.")
	if skAir == nil || skAir.Name != "airline-sop" || len(skAir.Tools) != 4 {
		t.Fatalf("expected airline-sop with 4 tools, got %+v", skAir)
	}

	// Auto-match retail policy
	skRet := reg.Match("As a retail agent, cancel pending order or return_delivered_order_items and exchange_delivered_order_items.")
	if skRet == nil || skRet.Name != "retail-sop" {
		t.Fatalf("expected retail-sop, got %+v", skRet)
	}

	// Hot-override from external directory
	extDir := t.TempDir()
	custom := "---\nname: airline-sop\ndescription: Custom override\ntriggers: [\"airline\", \"reservation\"]\ntools: [\"policy_check_action\"]\n---\nCustom body\n"
	if err := os.WriteFile(filepath.Join(extDir, "airline_sop.md"), []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	reg2, err := NewRegistry(extDir)
	if err != nil {
		t.Fatal(err)
	}
	over, ok := reg2.Get("airline-sop")
	if !ok || over.Body != "Custom body" || len(over.Tools) != 1 {
		t.Fatalf("expected external override, got %+v", over)
	}
}
