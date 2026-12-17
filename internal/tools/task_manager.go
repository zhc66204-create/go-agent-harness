package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"go-agent-harness/internal/llm"
)

// BgTask represents a long-running background shell command managed by TaskManager.
type BgTask struct {
	ID        string
	Command   string
	LogPath   string
	StartedAt time.Time

	mu       sync.Mutex
	cmd      *exec.Cmd
	done     chan struct{}
	finished bool
	exitCode int
}

// TaskManager runs long-running commands asynchronously, streaming output directly to disk
// to prevent OOM and allowing the agent to wait, tail logs, or kill tasks via task_manage.
type TaskManager struct {
	WorkDir string
	LogDir  string

	mu    sync.Mutex
	seq   int
	tasks map[string]*BgTask
}

func NewTaskManager(workDir, logDir string) *TaskManager {
	if logDir == "" {
		logDir = "/tmp/harness_tasks"
	}
	return &TaskManager{
		WorkDir: workDir,
		LogDir:  logDir,
		tasks:   make(map[string]*BgTask),
	}
}

// Start launches a command in its own process group, streaming stdout/stderr directly to a log file.
// It waits up to initialWait before returning either the completed result or a RUNNING handle.
func (m *TaskManager) Start(ctx context.Context, command string, initialWait time.Duration) (*BgTask, bool, int, string, error) {
	_ = os.MkdirAll(m.LogDir, 0o755)

	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("task_%02d", m.seq)
	m.mu.Unlock()

	logPath := filepath.Join(m.LogDir, id+".log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, false, -1, "", fmt.Errorf("create task log: %w", err)
	}

	cmd := exec.Command("bash", "-lc", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Dir = safeWorkDir(m.WorkDir)
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return nil, false, -1, "", fmt.Errorf("start background task: %w", err)
	}

	t := &BgTask{
		ID:        id,
		Command:   command,
		LogPath:   logPath,
		StartedAt: time.Now(),
		cmd:       cmd,
		done:      make(chan struct{}),
	}

	m.mu.Lock()
	m.tasks[id] = t
	m.mu.Unlock()

	go func() {
		defer close(t.done)
		defer logFile.Close()
		err := cmd.Wait()
		code := 0
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
			} else {
				code = -1
			}
		}
		t.mu.Lock()
		t.finished = true
		t.exitCode = code
		t.mu.Unlock()
	}()

	if initialWait > 0 {
		select {
		case <-t.done:
		case <-ctx.Done():
		case <-time.After(initialWait):
		}
	}

	t.mu.Lock()
	fin := t.finished
	code := t.exitCode
	t.mu.Unlock()
	tail := readTailLines(logPath, 25)
	return t, fin, code, tail, nil
}

// Wait blocks up to waitDur for task completion and returns status + log tail.
func (m *TaskManager) Wait(ctx context.Context, id string, waitDur time.Duration) (bool, int, string, error) {
	t, ok := m.get(id)
	if !ok {
		return false, -1, "", fmt.Errorf("unknown task_id %q", id)
	}
	if waitDur > 0 {
		select {
		case <-t.done:
		case <-ctx.Done():
		case <-time.After(waitDur):
		}
	}
	t.mu.Lock()
	fin := t.finished
	code := t.exitCode
	t.mu.Unlock()
	return fin, code, readTailLines(t.LogPath, 30), nil
}

// Kill terminates a running task's entire process group.
func (m *TaskManager) Kill(id string) error {
	t, ok := m.get(id)
	if !ok {
		return fmt.Errorf("unknown task_id %q", id)
	}
	t.mu.Lock()
	cmd := t.cmd
	fin := t.finished
	t.mu.Unlock()
	if !fin && cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-t.done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// CloseAll kills any still-running background tasks on harness shutdown.
func (m *TaskManager) CloseAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.tasks))
	for id := range m.tasks {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		_ = m.Kill(id)
	}
}

func (m *TaskManager) get(id string) (*BgTask, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tasks[id]
	return t, ok
}

func (m *TaskManager) ListSummary() string {
	m.mu.Lock()
	ids := make([]string, 0, len(m.tasks))
	for id := range m.tasks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	m.mu.Unlock()

	if len(ids) == 0 {
		return "no background tasks"
	}
	var b strings.Builder
	for _, id := range ids {
		t, ok := m.get(id)
		if !ok {
			continue
		}
		t.mu.Lock()
		status := "running"
		if t.finished {
			status = fmt.Sprintf("done(exit=%d)", t.exitCode)
		}
		t.mu.Unlock()
		fmt.Fprintf(&b, "- %s [%s] elapsed=%s log=%s cmd=%q\n",
			t.ID, status, time.Since(t.StartedAt).Round(time.Second), t.LogPath, truncateCmd(t.Command, 80))
	}
	return b.String()
}

// TaskManageTool exposes background task inspection/wait/kill to the LLM.
type TaskManageTool struct {
	Manager *TaskManager
}

func (t *TaskManageTool) Name() string     { return "task_manage" }
func (t *TaskManageTool) Group() string    { return "runtime" }
func (t *TaskManageTool) IsReadOnly() bool { return true }

func (t *TaskManageTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "task_manage",
			Description: "Inspect, wait on, read recent logs from, or kill long-running background bash tasks started with bash(run_in_background=true).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"wait", "logs", "kill", "list"},
						"description": "Operation to perform: 'wait' (block up to wait_sec for completion), 'logs' (return latest log tail), 'kill' (terminate process group), or 'list' (show all background tasks).",
					},
					"task_id": map[string]any{
						"type":        "string",
						"description": "Background task ID (e.g. 'task_01'). Required for wait, logs, and kill.",
					},
					"wait_sec": map[string]any{
						"type":        "integer",
						"description": "Seconds to wait when action='wait' (default 20, max 120).",
					},
				},
				"required": []string{"action"},
			},
		},
	}
}

func (t *TaskManageTool) Execute(ctx context.Context, rawArgs string) ExecResult {
	var args struct {
		Action  string `json:"action"`
		TaskID  string `json:"task_id"`
		WaitSec int    `json:"wait_sec"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
		return ExecResult{Output: "error: invalid task_manage arguments", ExitCode: 1, IsError: true}
	}

	switch args.Action {
	case "list":
		return ExecResult{Output: t.Manager.ListSummary(), ExitCode: 0}
	case "logs":
		fin, code, tail, err := t.Manager.Wait(ctx, args.TaskID, 0)
		if err != nil {
			return ExecResult{Output: "error: " + err.Error(), ExitCode: 1, IsError: true}
		}
		state := "RUNNING"
		if fin {
			state = fmt.Sprintf("DONE (exit_code=%d)", code)
		}
		return ExecResult{Output: fmt.Sprintf("task=%s state=%s\n--- recent logs ---\n%s", args.TaskID, state, tail), ExitCode: 0}
	case "wait":
		ws := args.WaitSec
		if ws <= 0 {
			ws = 20
		}
		if ws > 120 {
			ws = 120
		}
		fin, code, tail, err := t.Manager.Wait(ctx, args.TaskID, time.Duration(ws)*time.Second)
		if err != nil {
			return ExecResult{Output: "error: " + err.Error(), ExitCode: 1, IsError: true}
		}
		if fin {
			return ExecResult{
				Output:   fmt.Sprintf("task=%s DONE exit_code=%d\n--- recent logs ---\n%s", args.TaskID, code, tail),
				ExitCode: code,
				IsError:  code != 0,
			}
		}
		return ExecResult{
			Output:   fmt.Sprintf("task=%s STILL RUNNING after %ds\n--- recent logs ---\n%s", args.TaskID, ws, tail),
			ExitCode: 0,
		}
	case "kill":
		if err := t.Manager.Kill(args.TaskID); err != nil {
			return ExecResult{Output: "error: " + err.Error(), ExitCode: 1, IsError: true}
		}
		return ExecResult{Output: fmt.Sprintf("ok: killed %s", args.TaskID), ExitCode: 0}
	default:
		return ExecResult{Output: fmt.Sprintf("error: unknown action %q (expected wait|logs|kill|list)", args.Action), ExitCode: 1, IsError: true}
	}
}

func readTailLines(path string, maxLines int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "(no log output yet)"
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

func truncateCmd(s string, max int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ; ")
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
