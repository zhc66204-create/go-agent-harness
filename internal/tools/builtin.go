package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"go-agent-harness/internal/llm"
)

// RegisterCoreTools registers the baseline tools (bash, finish).
// When usePersistentShell is true, bash reuses a single persistent bash process across calls.
func RegisterCoreTools(reg *Registry, defaultBashTimeout time.Duration, usePersistentShell bool, tm *TaskManager) {
	if defaultBashTimeout <= 0 {
		defaultBashTimeout = 60 * time.Second
	}
	var shell *PersistentShell
	if usePersistentShell {
		shell = NewPersistentShell(reg.WorkDir, 2<<20)
		reg.AddCloser(shell.Close)
	}
	reg.Register(&BashTool{
		WorkDir:         reg.WorkDir,
		DefaultTimeout:  defaultBashTimeout,
		IdleTimeout:     45 * time.Second,
		MaxTimeout:      300 * time.Second,
		MaxCaptureBytes: 2 << 20, // 2 MiB
		Session:         shell,
		Tasks:           tm,
	})
	reg.Register(&FinishTool{})
}

// RegisterStructuredTools registers the orthogonal fs_read + fs_write tools (exp2 / exp3).
func RegisterStructuredTools(reg *Registry) {
	reg.Register(&ReadFileTool{WorkDir: reg.WorkDir})
	reg.Register(&GrepFilesTool{WorkDir: reg.WorkDir})
	reg.Register(&GlobFilesTool{WorkDir: reg.WorkDir})
	reg.Register(&EditFileTool{WorkDir: reg.WorkDir})
	reg.Register(&WriteFileTool{WorkDir: reg.WorkDir})
}

// RegisterReadOnlyTools registers a strictly read-only toolset (read_file, grep_files, glob_files, finish)
// for safe parallel exploration and independent review sub-agents.
func RegisterReadOnlyTools(reg *Registry) {
	reg.Register(&FinishTool{})
	reg.Register(&ReadFileTool{WorkDir: reg.WorkDir})
	reg.Register(&GrepFilesTool{WorkDir: reg.WorkDir})
	reg.Register(&GlobFilesTool{WorkDir: reg.WorkDir})
}

// RegisterRuntimeTools registers async background task management and structured todo planning tools.
func RegisterRuntimeTools(reg *Registry, tm *TaskManager, todo *TodoStore) {
	if tm != nil {
		reg.AddCloser(tm.CloseAll)
		reg.Register(&TaskManageTool{Manager: tm})
	}
	if todo != nil {
		reg.TodoStore = todo
		reg.Register(&TodoWriteTool{Store: todo})
	}
}

// ---- 1. bash ----

type BashTool struct {
	WorkDir         string
	DefaultTimeout  time.Duration
	IdleTimeout     time.Duration
	MaxTimeout      time.Duration
	MaxCaptureBytes int
	Session         *PersistentShell // optional persistent bash session (preserves cd & env vars)
	Tasks           *TaskManager     // optional background task manager
}

func (t *BashTool) Name() string     { return "bash" }
func (t *BashTool) Group() string    { return "core" }
func (t *BashTool) IsReadOnly() bool { return false }

func (t *BashTool) Definition() llm.ToolDef {
	props := map[string]any{
		"command": map[string]any{
			"type":        "string",
			"description": "Shell command string to execute. In persistent shell mode, cd and exported environment variables carry over across calls.",
		},
		"timeout_sec": map[string]any{
			"type":        "integer",
			"description": "Optional command timeout in seconds (default 60, max 300). Increase this (e.g. 180-300) for slow installs/builds like apt-get, pip, or make.",
		},
	}
	if t.Tasks != nil {
		props["run_in_background"] = map[string]any{
			"type":        "boolean",
			"description": "Set true for long-running builds, installs, or servers; returns a task_id immediately (after a brief wait) so you can monitor logs or wait via task_manage.",
		}
	}
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "bash",
			Description: "Execute a shell command in the working directory and return exit code + combined stdout/stderr. Use this for running tests, builds, git, and package installs. For reading/searching/editing files, prefer read_file/grep_files/glob_files/edit_file/write_file when available.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": props,
				"required":   []string{"command"},
			},
		},
	}
}

func (t *BashTool) Execute(ctx context.Context, rawArgs string) ExecResult {
	var args struct {
		Command         string `json:"command"`
		TimeoutSec      int    `json:"timeout_sec"`
		Timeout         int    `json:"timeout"` // alias: models frequently pass "timeout" instead of "timeout_sec"
		RunInBackground bool   `json:"run_in_background"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil || strings.TrimSpace(args.Command) == "" {
		return ExecResult{Output: "error: invalid bash arguments, require non-empty 'command'", ExitCode: 1, IsError: true}
	}

	// Async background execution for long-running commands/servers.
	if args.RunInBackground && t.Tasks != nil {
		task, finished, code, tail, err := t.Tasks.Start(ctx, args.Command, 2*time.Second)
		if err != nil {
			return ExecResult{Output: "error: " + err.Error(), ExitCode: 1, IsError: true}
		}
		if finished {
			return ExecResult{
				Output:   fmt.Sprintf("exit_code=%d\n%s", code, tail),
				ExitCode: code,
				IsError:  code != 0,
			}
		}
		return ExecResult{
			Output: fmt.Sprintf("[RUNNING IN BACKGROUND] task_id=%s log=%s\n--- initial output ---\n%s\n(Use task_manage with action='wait'|'logs'|'kill' and task_id=%q to manage it.)",
				task.ID, task.LogPath, tail, task.ID),
			ExitCode: 0,
		}
	}

	timeout := t.DefaultTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	reqSec := args.TimeoutSec
	if reqSec <= 0 {
		reqSec = args.Timeout
	}
	if reqSec > 0 {
		req := time.Duration(reqSec) * time.Second
		if t.MaxTimeout > 0 && req > t.MaxTimeout {
			req = t.MaxTimeout
		}
		timeout = req
	}

	// Persistent stateful shell mode (preserves cd, env vars, virtualenvs + dual idle/hard timeout).
	if t.Session != nil {
		idle := t.IdleTimeout
		if idle <= 0 || idle > timeout {
			idle = timeout
		}
		return t.Session.Run(ctx, args.Command, timeout, idle)
	}

	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command("bash", "-lc", args.Command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Dir = safeWorkDir(t.WorkDir)
	buf := &limitedBuffer{limit: t.MaxCaptureBytes}
	cmd.Stdout = buf
	cmd.Stderr = buf

	if err := cmd.Start(); err != nil {
		return ExecResult{
			Output:   fmt.Sprintf("exit_code=-1\n[harness exec error]: %v", err),
			ExitCode: -1,
			IsError:  true,
		}
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	var err error
	timedOut := false
	select {
	case err = <-waitDone:
	case <-cmdCtx.Done():
		timedOut = true
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		err = <-waitDone
	}

	exitCode := 0
	isErr := false
	captured := buf.String()
	if timedOut {
		isErr = true
		exitCode = 124
		captured += fmt.Sprintf("\n[harness timeout]: command exceeded %s and process group was killed", timeout)
	} else if err != nil {
		isErr = true
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
			captured += "\n[harness exec error]: " + err.Error()
		}
	}
	out := fmt.Sprintf("exit_code=%d\n%s", exitCode, captured)
	return ExecResult{Output: out, ExitCode: exitCode, IsError: isErr, TimedOut: timedOut}
}

// ---- 2. finish ----

type FinishTool struct{}

func (t *FinishTool) Name() string     { return "finish" }
func (t *FinishTool) Group() string    { return "core" }
func (t *FinishTool) IsReadOnly() bool { return true }

func (t *FinishTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "finish",
			Description: "Call this tool once you have completed the task and verified your final changes with a passing check command.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"summary": map[string]any{
						"type":        "string",
						"description": "Concise summary of the root cause, changes made, and verification command results.",
					},
				},
				"required": []string{"summary"},
			},
		},
	}
}

func (t *FinishTool) Execute(_ context.Context, rawArgs string) ExecResult {
	return ExecResult{Output: "ok: finish acknowledged", ExitCode: 0}
}

// ---- 3. read_file ----

type ReadFileTool struct {
	WorkDir string
}

func (t *ReadFileTool) Name() string     { return "read_file" }
func (t *ReadFileTool) Group() string    { return "fs_read" }
func (t *ReadFileTool) IsReadOnly() bool { return true }

func (t *ReadFileTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "read_file",
			Description: "Read a range of lines from a file with 1-based line numbers. Safer and more token-efficient than running cat or sed.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Path to the file to read (relative to working directory or absolute).",
					},
					"start_line": map[string]any{
						"type":        "integer",
						"description": "1-based inclusive start line number (default 1).",
					},
					"end_line": map[string]any{
						"type":        "integer",
						"description": "1-based inclusive end line number (default start_line + 120).",
					},
				},
				"required": []string{"path"},
			},
		},
	}
}

func (t *ReadFileTool) Execute(_ context.Context, rawArgs string) ExecResult {
	var args struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil || args.Path == "" {
		return ExecResult{Output: "error: invalid read_file arguments (require non-empty 'path')", ExitCode: 1, IsError: true}
	}
	p := resolvePath(t.WorkDir, args.Path)
	data, err := os.ReadFile(p)
	if err != nil {
		return ExecResult{Output: "error reading file: " + err.Error(), ExitCode: 1, IsError: true}
	}
	lines := strings.Split(string(data), "\n")
	start := args.StartLine
	if start < 1 {
		start = 1
	}
	end := args.EndLine
	if end < start {
		end = start + 120
	}
	if end > len(lines) {
		end = len(lines)
	}
	if start > len(lines) {
		return ExecResult{Output: fmt.Sprintf("file has only %d lines", len(lines)), ExitCode: 0}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Showing lines %d-%d of %d (%s):\n", start, end, len(lines), args.Path)
	for i := start; i <= end; i++ {
		fmt.Fprintf(&b, "%d: %s\n", i, lines[i-1])
	}
	return ExecResult{Output: b.String(), ExitCode: 0}
}

// ---- 4. grep_files ----

type GrepFilesTool struct {
	WorkDir string
}

func (t *GrepFilesTool) Name() string     { return "grep_files" }
func (t *GrepFilesTool) Group() string    { return "fs_read" }
func (t *GrepFilesTool) IsReadOnly() bool { return true }

func (t *GrepFilesTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "grep_files",
			Description: "Search text files under a directory using a Go regular expression. Automatically skips .git, node_modules, __pycache__, and binary files, and caps results to keep output concise.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "Regular expression pattern (RE2 syntax) to search for.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Directory or file path to search (relative to working directory or absolute; default '.').",
					},
					"glob": map[string]any{
						"type":        "string",
						"description": "Optional filename glob filter (e.g. '*.py', '*.go', '*.h').",
					},
					"max_results": map[string]any{
						"type":        "integer",
						"description": "Maximum number of matching lines to return (default 50, max 200).",
					},
				},
				"required": []string{"pattern"},
			},
		},
	}
}

func (t *GrepFilesTool) Execute(_ context.Context, rawArgs string) ExecResult {
	var args struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Glob       string `json:"glob"`
		MaxResults int    `json:"max_results"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil || args.Pattern == "" {
		return ExecResult{Output: "error: invalid grep_files arguments (require non-empty 'pattern')", ExitCode: 1, IsError: true}
	}
	re, err := regexp.Compile(args.Pattern)
	if err != nil {
		return ExecResult{Output: "error: invalid regex pattern: " + err.Error(), ExitCode: 1, IsError: true}
	}
	maxRes := args.MaxResults
	if maxRes <= 0 {
		maxRes = 50
	}
	if maxRes > 200 {
		maxRes = 200
	}
	root := resolvePath(t.WorkDir, args.Path)
	if args.Path == "" {
		root = t.WorkDir
		if root == "" {
			root = "."
		}
	}

	var matches []string
	truncated := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if shouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if args.Glob != "" {
			ok, _ := filepath.Match(args.Glob, d.Name())
			if !ok {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil || info.Size() > 2<<20 {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			return nil // skip binary files
		}
		rel, _ := filepath.Rel(root, p)
		for idx, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				if len(line) > 300 {
					line = line[:300] + "..."
				}
				matches = append(matches, fmt.Sprintf("%s:%d: %s", rel, idx+1, line))
				if len(matches) >= maxRes {
					truncated = true
					return fs.SkipAll
				}
			}
		}
		return nil
	})

	if len(matches) == 0 {
		return ExecResult{Output: "no matches found", ExitCode: 0}
	}
	out := strings.Join(matches, "\n")
	if truncated {
		out += fmt.Sprintf("\n... [truncated at %d matches; narrow pattern, path, or glob]", maxRes)
	}
	return ExecResult{Output: out, ExitCode: 0}
}

// ---- 5. glob_files ----

type GlobFilesTool struct {
	WorkDir string
}

func (t *GlobFilesTool) Name() string     { return "glob_files" }
func (t *GlobFilesTool) Group() string    { return "fs_read" }
func (t *GlobFilesTool) IsReadOnly() bool { return true }

func (t *GlobFilesTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "glob_files",
			Description: "Find files matching a filename or path pattern under a directory. Automatically skips .git, node_modules, and __pycache__.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "Glob pattern matched against filename or relative path (e.g. '*.go', '*test*.py', 'src/*.c').",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Root directory to search (relative to working directory or absolute; default '.').",
					},
					"max_results": map[string]any{
						"type":        "integer",
						"description": "Maximum number of file paths to return (default 100, max 300).",
					},
				},
				"required": []string{"pattern"},
			},
		},
	}
}

func (t *GlobFilesTool) Execute(_ context.Context, rawArgs string) ExecResult {
	var args struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		MaxResults int    `json:"max_results"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil || args.Pattern == "" {
		return ExecResult{Output: "error: invalid glob_files arguments (require non-empty 'pattern')", ExitCode: 1, IsError: true}
	}
	maxRes := args.MaxResults
	if maxRes <= 0 {
		maxRes = 100
	}
	if maxRes > 300 {
		maxRes = 300
	}
	root := resolvePath(t.WorkDir, args.Path)
	if args.Path == "" {
		root = t.WorkDir
		if root == "" {
			root = "."
		}
	}

	pat := strings.TrimPrefix(args.Pattern, "**/")
	var found []string
	truncated := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if shouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		okBase, _ := filepath.Match(pat, d.Name())
		okRel, _ := filepath.Match(pat, rel)
		if okBase || okRel {
			found = append(found, rel)
			if len(found) >= maxRes {
				truncated = true
				return fs.SkipAll
			}
		}
		return nil
	})
	if len(found) == 0 {
		return ExecResult{Output: "no files matched", ExitCode: 0}
	}
	out := strings.Join(found, "\n")
	if truncated {
		out += fmt.Sprintf("\n... [truncated at %d files]", maxRes)
	}
	return ExecResult{Output: out, ExitCode: 0}
}

// ---- 6. edit_file ----

type EditFileTool struct {
	WorkDir string
}

func (t *EditFileTool) Name() string     { return "edit_file" }
func (t *EditFileTool) Group() string    { return "fs_write" }
func (t *EditFileTool) IsReadOnly() bool { return false }

func (t *EditFileTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "edit_file",
			Description: "Replace an exact verbatim snippet in an existing file. Preferred over sed/awk for surgical code edits. Read the file first to ensure exact whitespace match.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Path to the existing file to edit (relative to working directory or absolute).",
					},
					"target": map[string]any{
						"type":        "string",
						"description": "Exact verbatim text snippet to replace (including indentation and newlines). Must appear exactly once in the file; include 2-3 surrounding lines if needed for uniqueness.",
					},
					"replacement": map[string]any{
						"type":        "string",
						"description": "Replacement text to substitute in place of target (pass empty string to delete target).",
					},
				},
				"required": []string{"path", "target", "replacement"},
			},
		},
	}
}

func (t *EditFileTool) Execute(_ context.Context, rawArgs string) ExecResult {
	var args struct {
		Path        string `json:"path"`
		Target      string `json:"target"`
		Replacement string `json:"replacement"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil || args.Path == "" || args.Target == "" {
		return ExecResult{Output: "error: invalid edit_file arguments (need path, target, replacement)", ExitCode: 1, IsError: true}
	}
	p := resolvePath(t.WorkDir, args.Path)
	data, err := os.ReadFile(p)
	if err != nil {
		return ExecResult{Output: "error reading file: " + err.Error(), ExitCode: 1, IsError: true}
	}
	content := string(data)
	count := strings.Count(content, args.Target)
	if count == 0 {
		return ExecResult{Output: "error: target snippet not found in file; call read_file to inspect exact lines", ExitCode: 1, IsError: true}
	}
	if count > 1 {
		return ExecResult{Output: fmt.Sprintf("error: target snippet matched %d times; include more surrounding lines for uniqueness", count), ExitCode: 1, IsError: true}
	}
	updated := strings.Replace(content, args.Target, args.Replacement, 1)
	if err := os.WriteFile(p, []byte(updated), 0o644); err != nil {
		return ExecResult{Output: "error writing file: " + err.Error(), ExitCode: 1, IsError: true}
	}
	return ExecResult{Output: "ok: file updated successfully", ExitCode: 0}
}

// ---- 7. write_file ----

type WriteFileTool struct {
	WorkDir string
}

func (t *WriteFileTool) Name() string     { return "write_file" }
func (t *WriteFileTool) Group() string    { return "fs_write" }
func (t *WriteFileTool) IsReadOnly() bool { return false }

func (t *WriteFileTool) Definition() llm.ToolDef {
	return llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "write_file",
			Description: "Create a new file or overwrite an existing file with full content. Automatically creates parent directories if needed. Prefer edit_file for small edits to existing files.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Path of the file to create or overwrite (relative to working directory or absolute).",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "Full text content to write to the file.",
					},
				},
				"required": []string{"path", "content"},
			},
		},
	}
}

func (t *WriteFileTool) Execute(_ context.Context, rawArgs string) ExecResult {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(rawArgs), &args); err != nil || args.Path == "" {
		return ExecResult{Output: "error: invalid write_file arguments (need path, content)", ExitCode: 1, IsError: true}
	}
	p := resolvePath(t.WorkDir, args.Path)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return ExecResult{Output: "error creating parent directories: " + err.Error(), ExitCode: 1, IsError: true}
	}
	if err := os.WriteFile(p, []byte(args.Content), 0o644); err != nil {
		return ExecResult{Output: "error writing file: " + err.Error(), ExitCode: 1, IsError: true}
	}
	return ExecResult{Output: fmt.Sprintf("ok: wrote %d bytes to %s", len(args.Content), args.Path), ExitCode: 0}
}

// ---- Helpers ----

func resolvePath(workDir, p string) string {
	if filepath.IsAbs(p) || workDir == "" {
		return p
	}
	return filepath.Join(workDir, p)
}

// safeWorkDir resolves a valid absolute directory for cmd.Dir even if the original
// working directory was deleted and recreated by an agent command (avoiding stale "." inode -> chdir ENOENT).
func safeWorkDir(dir string) string {
	if dir != "" && dir != "." {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		if info, err := os.Stat(cwd); err == nil && info.IsDir() {
			return cwd
		}
	}
	if info, err := os.Stat("/app"); err == nil && info.IsDir() {
		return "/app"
	}
	return "/"
}

func shouldSkipDir(name string) bool {
	return name == ".git" || name == "node_modules" || name == "__pycache__" || name == ".venv"
}

// limitedBuffer caps in-memory capture to prevent runaway stdout from OOMing the harness.
type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		_, _ = b.buf.Write(p[:rem])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.truncated {
		return b.buf.String() + "\n[harness capture limit reached: further output dropped]"
	}
	return b.buf.String()
}
