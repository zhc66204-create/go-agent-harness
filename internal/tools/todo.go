package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"go-agent-harness/internal/llm"
)

// TodoItem represents a single checklist item in the agent's structured scratchpad.
type TodoItem struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Status  string `json:"status"` // "pending" | "in_progress" | "done"
}

// TodoStore holds the agent's structured task plan in memory (so it never pollutes /app or git status)
// and formats it for re-injection after context compaction.
type TodoStore struct {
	mu    sync.RWMutex
	items []TodoItem
}

func NewTodoStore() *TodoStore {
	return &TodoStore{}
}

func (s *TodoStore) Replace(items []TodoItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]TodoItem, len(items))
	copy(cp, items)
	s.items = cp
}

func (s *TodoStore) PendingCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, it := range s.items {
		if it.Status != "done" {
			n++
		}
	}
	return n
}

// RenderMarkdown formats the active checklist for re-injection after Stage 2 compaction.
func (s *TodoStore) RenderMarkdown() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<active_todo_plan>\n")
	for _, it := range s.items {
		mark := "[ ]"
		switch it.Status {
		case "done":
			mark = "[x]"
		case "in_progress":
			mark = "[~]"
		}
		fmt.Fprintf(&b, "- %s (%s) %s\n", mark, it.ID, it.Content)
	}
	b.WriteString("</active_todo_plan>")
	return b.String()
}

// TodoWriteTool lets the agent maintain a structured checklist that survives context compaction.
type TodoWriteTool struct {
	Store *TodoStore
}

func (t *TodoWriteTool) Name() string     { return "todo_write" }
func (t *TodoWriteTool) Group() string    { return "runtime" }
func (t *TodoWriteTool) IsReadOnly() bool { return true }

func (t *TodoWriteTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "todo_write",
			Description: "Create or update your structured task checklist for multi-step problems. The checklist is preserved across context compactions so you never lose track of requirements or verification steps.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"items": map[string]any{
						"type":        "array",
						"description": "Full ordered list of checklist items replacing the previous list.",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"id":      map[string]any{"type": "string", "description": "Short unique identifier (e.g. '1', 'build', 'verify')."},
								"content": map[string]any{"type": "string", "description": "Concrete step or requirement to complete."},
								"status":  map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "done"}, "description": "Current status of this item."},
							},
							"required": []string{"id", "content", "status"},
						},
					},
				},
				"required": []string{"items"},
			},
		},
	}
}

func (t *TodoWriteTool) Execute(_ context.Context, rawArgs string) ExecResult {
	var args struct {
		Items []TodoItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return ExecResult{Output: "error: invalid todo_write arguments: " + err.Error(), ExitCode: 1, IsError: true}
	}
	for i := range args.Items {
		st := strings.ToLower(strings.TrimSpace(args.Items[i].Status))
		if st != "pending" && st != "in_progress" && st != "done" {
			return ExecResult{
				Output:   fmt.Sprintf("error: invalid status %q for item %q (expected pending|in_progress|done)", args.Items[i].Status, args.Items[i].ID),
				ExitCode: 1,
				IsError:  true,
			}
		}
		args.Items[i].Status = st
	}
	t.Store.Replace(args.Items)
	return ExecResult{
		Output:   fmt.Sprintf("ok: updated %d todo items (%d remaining)\n%s", len(args.Items), t.Store.PendingCount(), t.Store.RenderMarkdown()),
		ExitCode: 0,
	}
}
