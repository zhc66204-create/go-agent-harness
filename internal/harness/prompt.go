package harness

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

//go:embed prompts/system_base.md
var systemBasePrompt string

//go:embed prompts/system_guardrails.md
var systemGuardrailsPrompt string

//go:embed prompts/system_subagents.md
var systemSubagentsPrompt string

//go:embed prompts/subagent_readonly.md
var subagentReadOnlyPrompt string

//go:embed prompts/subagent_worker.md
var subagentWorkerPrompt string

const maxProjectInstructionsBytes = 4096

// buildSystemPrompt assembles ONLY trusted, static harness instructions for the `system` role.
// Repository-level files (AGENTS.md / CLAUDE.md) are intentionally excluded from `system` and
// placed in the `user` channel under <project-instructions> to enforce strict trust-boundary
// isolation and preserve cross-repo KV prompt cache prefixes.
func buildSystemPrompt(cfg Config) string {
	// Isolated sub-agent system prompts (never leak root bash/subagent instructions into readonly children).
	if cfg.SubagentDepth > 0 {
		var base string
		if cfg.SubagentMode == "worker" {
			base = strings.TrimSpace(subagentWorkerPrompt)
		} else {
			base = strings.TrimSpace(subagentReadOnlyPrompt)
		}
		if strings.TrimSpace(cfg.SubagentRole) != "" {
			return fmt.Sprintf("%s\n\nAssigned Role: %s", base, strings.TrimSpace(cfg.SubagentRole))
		}
		return base
	}

	var b strings.Builder
	b.WriteString(strings.TrimSpace(systemBasePrompt))
	if cfg.EnableGuardrails {
		b.WriteString("\n\n")
		b.WriteString(strings.TrimSpace(systemGuardrailsPrompt))
	}
	if cfg.EnableSubagents {
		b.WriteString("\n\n")
		b.WriteString(strings.TrimSpace(systemSubagentsPrompt))
	}
	return b.String()
}

// buildInitialUserPrompt constructs the initial `user` message, isolating untrusted repository
// instructions (AGENTS.md / CLAUDE.md) inside <project-instructions> tags separate from <user-task>.
func buildInitialUserPrompt(workDir, task string, cfg Config) string {
	task = strings.TrimSpace(task)
	if cfg.SubagentDepth > 0 {
		return task
	}
	projDoc, fileName := loadProjectInstructions(workDir)
	if projDoc == "" {
		return task
	}
	return fmt.Sprintf("<project-instructions source=%q>\n%s\n</project-instructions>\n\n<user-task>\n%s\n</user-task>", fileName, projDoc, task)
}

// wrapSystemReminder wraps runtime harness steering messages (Verify Gate, Stagnation Nudge,
// Budget Ramp, Pinned TODO) inside <system-reminder> tags so they are clearly separated from
// real user input while keeping the static `system` prefix KV-cacheable.
func wrapSystemReminder(content string) string {
	return fmt.Sprintf("<system-reminder>\n%s\n</system-reminder>", strings.TrimSpace(content))
}

func loadProjectInstructions(workDir string) (string, string) {
	if workDir == "" {
		return "", ""
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		p := filepath.Join(workDir, name)
		data, err := os.ReadFile(p)
		if err != nil || len(strings.TrimSpace(string(data))) == 0 {
			continue
		}
		text := strings.TrimSpace(string(data))
		if len(text) > maxProjectInstructionsBytes {
			text = text[:maxProjectInstructionsBytes] + "\n... [truncated]"
		}
		return text, name
	}
	return "", ""
}
