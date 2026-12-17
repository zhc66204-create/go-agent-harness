package compaction

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go-agent-harness/internal/llm"
)

var existingSpillRe = regexp.MustCompile(`full output saved to ([^\s—]+)`)

// ObservationMaskingCompactor masks old role="tool" observations outside the recent Turn window,
// spilling full originals to disk first so the agent can still retrieve them via read_file/grep_files.
// Uses batch cooldown to avoid breaking KV prompt prefix cache every single step.
type ObservationMaskingCompactor struct {
	SpillDir      string
	TriggerTokens int // minimum prompt tokens to trigger (default 6000)
	TriggerTurns  int // or minimum turn count to trigger (default 8)
	KeepRecent    int // number of recent atomic turns to keep unmasked (default 4)
	MinBytes      int // skip tiny outputs already smaller than this (default 120)
	CooldownSteps int // minimum steps between masking passes for KV cache stability (default 3)

	lastMaskStep int
}

func (c *ObservationMaskingCompactor) Name() string { return "observation_masking" }

func (c *ObservationMaskingCompactor) Compact(_ context.Context, cctx Context, messages []llm.Message) (Result, error) {
	keepRecent := c.KeepRecent
	if keepRecent <= 0 {
		keepRecent = 4
	}
	minBytes := c.MinBytes
	if minBytes <= 0 {
		minBytes = 120
	}
	triggerTokens := c.TriggerTokens
	if triggerTokens <= 0 {
		triggerTokens = 6000
	}
	triggerTurns := c.TriggerTurns
	if triggerTurns <= 0 {
		triggerTurns = 8
	}
	cooldown := c.CooldownSteps
	if cooldown <= 0 {
		cooldown = 3
	}
	spillDir := c.SpillDir
	if spillDir == "" {
		spillDir = "/tmp/harness_spill"
	}

	header, turns := splitHeaderAndTurns(messages)
	if len(turns) <= keepRecent {
		return Result{Messages: messages}, nil
	}
	if cctx.LastPromptTokens < triggerTokens && len(turns) < triggerTurns {
		return Result{Messages: messages}, nil
	}
	if c.lastMaskStep > 0 && cctx.Step-c.lastMaskStep < cooldown {
		return Result{Messages: messages}, nil
	}

	cutoff := len(turns) - keepRecent
	masked := 0
	spilled := 0

	for ti := 0; ti < cutoff; ti++ {
		for mi := range turns[ti].Messages {
			msg := &turns[ti].Messages[mi]
			if msg.Role != "tool" {
				continue
			}
			if len(msg.Content) < minBytes || strings.HasPrefix(msg.Content, "[MASKED_OBS]") {
				continue
			}

			// Reuse L1 spill path if already spilled on execution; otherwise spill full output now.
			spillPath := ""
			if m := existingSpillRe.FindStringSubmatch(msg.Content); len(m) == 2 {
				spillPath = m[1]
			} else {
				_ = os.MkdirAll(spillDir, 0o755)
				safeID := sanitizeID(msg.ToolCallID)
				if safeID == "" {
					safeID = fmt.Sprintf("t%d_m%d", ti, mi)
				}
				spillPath = filepath.Join(spillDir, fmt.Sprintf("obs_turn%02d_%s_%s.log", ti+1, msg.Name, safeID))
				if err := os.WriteFile(spillPath, []byte(msg.Content), 0o644); err == nil {
					spilled++
				}
			}

			head := firstNonEmptyLine(msg.Content, 140)
			msg.Content = fmt.Sprintf(
				"[MASKED_OBS] tool=%s bytes=%d saved=%s\nhead: %s\n(DO NOT `cat` this file; use read_file(start_line, end_line) or grep_files if specific lines are needed.)",
				msg.Name, len(msg.Content), spillPath, head,
			)
			masked++
		}
	}

	if masked == 0 {
		return Result{Messages: messages}, nil
	}

	c.lastMaskStep = cctx.Step
	out := flattenTurns(header, nil, turns)
	return Result{
		Messages:       out,
		Compacted:      true,
		Strategy:       c.Name(),
		MaskedMessages: masked,
		SpilledFiles:   spilled,
		Note:           fmt.Sprintf("masked %d old tool observations (%d newly spilled to disk)", masked, spilled),
	}, nil
}

func firstNonEmptyLine(s string, maxLen int) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > maxLen {
				return line[:maxLen] + "..."
			}
			return line
		}
	}
	return "(empty)"
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 24 {
		return out[:24]
	}
	return out
}
