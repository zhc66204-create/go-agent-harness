package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"go-agent-harness/internal/llm"
)

// SubagentRequest defines one independent subtask to run in an isolated child Runner.
type SubagentRequest struct {
	ID       string `json:"id"`
	Role     string `json:"role"`
	Prompt   string `json:"prompt"`
	Mode     string `json:"mode,omitempty"`      // "readonly" (default) | "worker"
	Model    string `json:"model,omitempty"`     // optional override: "" (fast default) | "reason" | explicit model ID
	MaxSteps int    `json:"max_steps,omitempty"` // default 12, capped at 25
}

// SubagentResult summarizes the outcome of a completed child Runner.
type SubagentResult struct {
	ID         string  `json:"id"`
	Role       string  `json:"role"`
	Model      string  `json:"model"`
	Mode       string  `json:"mode"`
	Finished   bool    `json:"finished"`
	StopReason string  `json:"stop_reason"`
	Steps      int     `json:"steps"`
	Tokens     int     `json:"tokens"`
	CostUSD    float64 `json:"cost_usd"`
	DurationMs int64   `json:"duration_ms"`
	Mutated    bool    `json:"mutated"`
	Summary    string  `json:"summary"`
	Error      string  `json:"error,omitempty"`
}

// SubagentExecutor runs one isolated subagent task. Injected by internal/harness to avoid circular imports.
type SubagentExecutor func(ctx context.Context, req SubagentRequest) SubagentResult

// RegisterSubagentTool adds the concurrent run_subagents tool to a Registry.
func RegisterSubagentTool(reg *Registry, exec SubagentExecutor, maxConcurrent int) {
	if exec == nil {
		return
	}
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	reg.Register(&runSubagentsTool{
		exec:          exec,
		maxConcurrent: maxConcurrent,
	})
}

type runSubagentsTool struct {
	exec          SubagentExecutor
	maxConcurrent int
}

func (t *runSubagentsTool) Name() string     { return "run_subagents" }
func (t *runSubagentsTool) Group() string    { return "runtime" }
func (t *runSubagentsTool) IsReadOnly() bool { return false }

func (t *runSubagentsTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "run_subagents",
			Description: "Spawn 1 to 6 independent sub-agents concurrently in isolated contexts to divide a long task into parallel subtasks (e.g., parallel codebase exploration, independent diff review, or concurrent edits on disjoint files). Each sub-agent returns only its concise final report so the main context stays clean.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tasks": map[string]any{
						"type":        "array",
						"description": "List of independent subtasks to execute concurrently (1 to 6 tasks).",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id": map[string]any{
									"type":        "string",
									"description": "Short unique identifier for this subtask (e.g. 'explore_schema', 'review_patch').",
								},
								"role": map[string]any{
									"type":        "string",
									"description": "Short role title for the sub-agent (e.g. 'Codebase Explorer', 'Patch Reviewer', 'Module Implementer').",
								},
								"prompt": map[string]any{
									"type":        "string",
									"description": "Self-contained task instructions for this sub-agent, including exact file paths, questions to answer, or disjoint files to edit.",
								},
								"mode": map[string]any{
									"type":        "string",
									"description": "Execution mode: 'readonly' (default, safe for parallel code reading/searching/reviewing) or 'worker' (full read+write tools for disjoint file edits).",
								},
								"model": map[string]any{
									"type":        "string",
									"description": "Optional model selector: omit or 'fast' for cheap fast exploration, 'reason' for complex analysis/math, or an explicit model ID.",
								},
								"max_steps": map[string]any{
									"type":        "integer",
									"description": "Optional step cap for this sub-agent (default 12, max 25).",
								},
							},
							"required": []string{"prompt"},
						},
					},
				},
				"required": []string{"tasks"},
			},
		},
	}
}

func (t *runSubagentsTool) Execute(ctx context.Context, rawArgs string) ExecResult {
	var in struct {
		Tasks []SubagentRequest `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &in); err != nil {
		return ExecResult{Output: fmt.Sprintf("invalid run_subagents args: %v", err), IsError: true, ExitCode: 1}
	}
	if len(in.Tasks) == 0 {
		return ExecResult{Output: "run_subagents requires at least 1 task in 'tasks'", IsError: true, ExitCode: 1}
	}
	if len(in.Tasks) > 6 {
		return ExecResult{Output: fmt.Sprintf("run_subagents accepts at most 6 tasks per batch (got %d)", len(in.Tasks)), IsError: true, ExitCode: 1}
	}

	// Normalize defaults before spawning goroutines.
	for i := range in.Tasks {
		if strings.TrimSpace(in.Tasks[i].ID) == "" {
			in.Tasks[i].ID = fmt.Sprintf("sub_%d", i+1)
		}
		if strings.TrimSpace(in.Tasks[i].Role) == "" {
			in.Tasks[i].Role = "Subagent"
		}
		mode := strings.ToLower(strings.TrimSpace(in.Tasks[i].Mode))
		if mode != "worker" {
			mode = "readonly"
		}
		in.Tasks[i].Mode = mode
		if in.Tasks[i].MaxSteps <= 0 {
			in.Tasks[i].MaxSteps = 12
		}
		if in.Tasks[i].MaxSteps > 25 {
			in.Tasks[i].MaxSteps = 25
		}
	}

	results := make([]SubagentResult, len(in.Tasks))
	sem := make(chan struct{}, t.maxConcurrent)
	var wg sync.WaitGroup

	for i, req := range in.Tasks {
		wg.Add(1)
		go func(idx int, r SubagentRequest) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = SubagentResult{
					ID:         r.ID,
					Role:       r.Role,
					Mode:       r.Mode,
					StopReason: "cancelled",
					Error:      ctx.Err().Error(),
				}
				return
			}
			results[idx] = t.exec(ctx, r)
		}(i, req)
	}
	wg.Wait()

	var sb strings.Builder
	anyMutated := false
	errCount := 0
	sb.WriteString(fmt.Sprintf("Completed %d concurrent sub-agent task(s):\n", len(results)))
	for _, r := range results {
		if r.Mutated {
			anyMutated = true
		}
		if r.Error != "" {
			errCount++
		}
		status := "OK"
		if r.Error != "" {
			status = "ERROR"
		} else if !r.Finished {
			status = "PARTIAL(" + r.StopReason + ")"
		}
		sb.WriteString(fmt.Sprintf("\n### [%s] %s (%s | model=%s | %s | steps=%d | tokens=%d | cost=$%.4f | %.1fs)\n",
			r.ID, r.Role, r.Mode, r.Model, status, r.Steps, r.Tokens, r.CostUSD, float64(r.DurationMs)/1000.0))
		if r.Error != "" {
			sb.WriteString("Error: " + r.Error + "\n")
		}
		if strings.TrimSpace(r.Summary) != "" {
			sb.WriteString(strings.TrimSpace(r.Summary) + "\n")
		}
	}

	return ExecResult{
		Output:   sb.String(),
		Mutated:  anyMutated,
		IsError:  errCount == len(results),
		ExitCode: 0,
	}
}
