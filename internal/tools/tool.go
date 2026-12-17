package tools

import (
	"context"
	"fmt"
	"sort"

	"go-agent-harness/internal/llm"
)

// ExecResult is the normalized result of executing a single tool call.
type ExecResult struct {
	Output    string
	ExitCode  int
	IsError   bool
	TimedOut  bool
	Spilled   bool
	Mutated   bool
	BlockedBy string
}

// Tool is the plugin interface implemented by every built-in or external tool.
type Tool interface {
	Name() string
	Group() string // "core" | "fs_read" | "fs_write"
	IsReadOnly() bool
	Definition() llm.ToolDef
	Execute(ctx context.Context, rawArgs string) ExecResult
}

// ToolCallContext carries per-call metadata through the middleware onion.
type ToolCallContext struct {
	Step      int
	Tool      Tool
	RawArgs   string
	WorkDir   string
	Mutated   bool
	BlockedBy string
}

// Handler executes a tool call (innermost is Tool.Execute).
type Handler func(ctx context.Context, tc *ToolCallContext) ExecResult

// Middleware wraps a Handler to add cross-cutting behavior (validation, loop breaking, mutation tracking, compaction).
type Middleware func(next Handler) Handler

// Chain composes middlewares in onion order: mws[0] is outermost, base is innermost.
func Chain(base Handler, mws ...Middleware) Handler {
	h := base
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// Registry manages loaded tools, runtime helpers (PersistentShell/TaskManager/TodoStore),
// and executes tool calls through the configured middleware chain.
type Registry struct {
	WorkDir     string
	TodoStore   *TodoStore
	closers     []func()
	tools       map[string]Tool
	order       []string
	middlewares []Middleware
}

func NewRegistry(workDir string) *Registry {
	return &Registry{
		WorkDir: workDir,
		tools:   make(map[string]Tool),
	}
}

// AddCloser registers a cleanup callback invoked when Registry.Close() runs.
func (r *Registry) AddCloser(fn func()) {
	if fn != nil {
		r.closers = append(r.closers, fn)
	}
}

// Close releases persistent shell sessions and kills any remaining background tasks.
func (r *Registry) Close() {
	for _, fn := range r.closers {
		fn()
	}
	r.closers = nil
}

// Register adds a tool to the registry.
func (r *Registry) Register(t Tool) {
	name := t.Name()
	if _, exists := r.tools[name]; !exists {
		r.order = append(r.order, name)
	}
	r.tools[name] = t
}

// Use appends one or more middlewares (first registered is outermost).
func (r *Registry) Use(mws ...Middleware) {
	r.middlewares = append(r.middlewares, mws...)
}

// Get looks up a registered tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.tools[name]
	return t, ok
}

// All returns all registered tools in registration order.
func (r *Registry) All() []Tool {
	out := make([]Tool, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.tools[name])
	}
	return out
}

// Definitions returns the OpenAI-compatible ToolDef list for all registered tools.
func (r *Registry) Definitions() []llm.ToolDef {
	defs := make([]llm.ToolDef, 0, len(r.order))
	for _, name := range r.order {
		defs = append(defs, r.tools[name].Definition())
	}
	return defs
}

// Execute dispatches a tool call through the middleware chain.
func (r *Registry) Execute(ctx context.Context, step int, name, rawArgs string) (*ToolCallContext, ExecResult) {
	t, ok := r.tools[name]
	if !ok {
		names := make([]string, 0, len(r.order))
		names = append(names, r.order...)
		sort.Strings(names)
		tc := &ToolCallContext{Step: step, RawArgs: rawArgs, WorkDir: r.WorkDir}
		return tc, ExecResult{
			Output:   fmt.Sprintf("error: unknown or disabled tool %q (available: %v)", name, names),
			ExitCode: 1,
			IsError:  true,
		}
	}

	tc := &ToolCallContext{
		Step:    step,
		Tool:    t,
		RawArgs: rawArgs,
		WorkDir: r.WorkDir,
	}
	base := func(c context.Context, call *ToolCallContext) ExecResult {
		return call.Tool.Execute(c, call.RawArgs)
	}
	handler := Chain(base, r.middlewares...)
	res := handler(ctx, tc)
	res.Mutated = res.Mutated || tc.Mutated
	if tc.BlockedBy != "" {
		res.BlockedBy = tc.BlockedBy
	}
	return tc, res
}
