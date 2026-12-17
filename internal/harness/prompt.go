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

const maxProjectInstructionsBytes = 4096

// buildSystemPrompt assembles the embedded system prompt templates and optionally injects
// repository-level instructions from AGENTS.md or CLAUDE.md if present in workDir.
func buildSystemPrompt(workDir string, cfg Config) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(systemBasePrompt))
	if cfg.EnableGuardrails {
		b.WriteString("\n\n")
		b.WriteString(strings.TrimSpace(systemGuardrailsPrompt))
	}
	if projDoc, fileName := loadProjectInstructions(workDir); projDoc != "" {
		fmt.Fprintf(&b, "\n\n## Project Instructions (from %s)\n%s", fileName, projDoc)
	}
	return b.String()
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
