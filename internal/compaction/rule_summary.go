package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go-agent-harness/internal/llm"
)

// RuleCheckpointCompactor is a zero-LLM-cost turn-level compactor.
// It collapses old atomic turns into a single structured checkpoint message containing:
// modified files, key commands run, and recent errors/spill paths, then drops the old turns.
type RuleCheckpointCompactor struct {
	TriggerTokens int
	TriggerTurns  int
	KeepRecent    int
}

func (c *RuleCheckpointCompactor) Name() string { return "rule_checkpoint" }

func (c *RuleCheckpointCompactor) Compact(_ context.Context, cctx Context, messages []llm.Message) (Result, error) {
	keepRecent := c.KeepRecent
	if keepRecent <= 0 {
		keepRecent = 5
	}
	triggerTokens := c.TriggerTokens
	if triggerTokens <= 0 {
		triggerTokens = 10000
	}
	triggerTurns := c.TriggerTurns
	if triggerTurns <= 0 {
		triggerTurns = 12
	}

	header, turns := splitHeaderAndTurns(messages)
	if len(turns) <= keepRecent+1 {
		return Result{Messages: messages}, nil
	}
	if cctx.LastPromptTokens < triggerTokens && len(turns) < triggerTurns {
		return Result{Messages: messages}, nil
	}

	dropCount := len(turns) - keepRecent
	oldTurns := turns[:dropCount]
	recentTurns := turns[dropCount:]

	summaryText := buildDeterministicCheckpoint(oldTurns)
	checkpointMsg := llm.Message{
		Role:    "user",
		Content: summaryText,
	}

	out := flattenTurns(header, []llm.Message{checkpointMsg}, recentTurns)
	return Result{
		Messages:     out,
		Compacted:    true,
		Strategy:     c.Name(),
		DroppedTurns: dropCount,
		Note:         fmt.Sprintf("collapsed %d old turns into deterministic checkpoint", dropCount),
	}, nil
}

func buildDeterministicCheckpoint(oldTurns []Turn) string {
	var (
		editedFiles []string
		editedSeen  = make(map[string]bool)
		commands    []string
		errorsList  []string
		prevSummary string
	)

	for _, t := range oldTurns {
		for _, m := range t.Messages {
			if m.Role == "user" && strings.HasPrefix(m.Content, "<compaction_checkpoint>") {
				prevSummary = m.Content
				continue
			}
			if m.Role == "assistant" {
				for _, tc := range m.ToolCalls {
					name := tc.Function.Name
					var args map[string]any
					_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
					switch name {
					case "edit_file", "write_file":
						if p, _ := args["path"].(string); p != "" && !editedSeen[p] {
							editedSeen[p] = true
							editedFiles = append(editedFiles, p)
						}
					case "bash":
						if cmd, _ := args["command"].(string); cmd != "" {
							cmd = strings.ReplaceAll(strings.TrimSpace(cmd), "\n", " ; ")
							if len(cmd) > 120 {
								cmd = cmd[:120] + "..."
							}
							commands = append(commands, cmd)
						}
					}
				}
			}
			if m.Role == "tool" {
				if strings.Contains(m.Content, "exit_code=") && !strings.HasPrefix(m.Content, "exit_code=0") {
					errorsList = append(errorsList, firstNonEmptyLine(m.Content, 140))
				} else if strings.HasPrefix(m.Content, "error:") || strings.HasPrefix(m.Content, "[HARNESS ") {
					errorsList = append(errorsList, firstNonEmptyLine(m.Content, 140))
				}
			}
		}
	}

	// Keep only the last 8 commands and last 5 errors so checkpoint stays compact.
	if len(commands) > 8 {
		commands = commands[len(commands)-8:]
	}
	if len(errorsList) > 5 {
		errorsList = errorsList[len(errorsList)-5:]
	}

	var b strings.Builder
	b.WriteString("<compaction_checkpoint>\n")
	fmt.Fprintf(&b, "Earlier %d turns were compacted to save context budget.\n", len(oldTurns))
	if prevSummary != "" {
		b.WriteString("- Prior checkpoint existed and was rolled forward.\n")
	}
	if len(editedFiles) > 0 {
		fmt.Fprintf(&b, "- Files modified via edit_file/write_file: %s\n", strings.Join(editedFiles, ", "))
	}
	if len(commands) > 0 {
		b.WriteString("- Recent commands executed:\n")
		for _, c := range commands {
			fmt.Fprintf(&b, "  * %s\n", c)
		}
	}
	if len(errorsList) > 0 {
		b.WriteString("- Notable errors / harness notices:\n")
		for _, e := range errorsList {
			fmt.Fprintf(&b, "  * %s\n", e)
		}
	}
	b.WriteString("Continue solving the original task without repeating already-failed steps.\n</compaction_checkpoint>")
	return b.String()
}
