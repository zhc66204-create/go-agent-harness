package harness

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go-agent-harness/internal/llm"
)

type fakeLLM struct {
	turns []*llm.ChatResponse
	idx   int
	reqs  []llm.ChatRequest
}

func (f *fakeLLM) Chat(_ context.Context, req llm.ChatRequest) (*llm.ChatResponse, error) {
	f.reqs = append(f.reqs, req)
	resp := f.turns[f.idx]
	f.idx++
	return resp, nil
}

func makeToolTurn(id, name, args string) *llm.ChatResponse {
	r := &llm.ChatResponse{Usage: llm.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120}}
	r.Choices = append(r.Choices, struct {
		Message      llm.Message `json:"message"`
		FinishReason string      `json:"finish_reason"`
	}{
		Message: llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{{
				ID:   id,
				Type: "function",
				Function: llm.FunctionCall{
					Name:      name,
					Arguments: args,
				},
			}},
		},
		FinishReason: "tool_calls",
	})
	return r
}

func makeTextTurn(text string) *llm.ChatResponse {
	r := &llm.ChatResponse{Usage: llm.Usage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120}}
	r.Choices = append(r.Choices, struct {
		Message      llm.Message `json:"message"`
		FinishReason string      `json:"finish_reason"`
	}{
		Message: llm.Message{
			Role:    "assistant",
			Content: text,
		},
		FinishReason: "stop",
	})
	return r
}

// TestToolSchemaContract enforces ACI hygiene: every registered tool and every parameter
// must have a non-empty description, valid type, and valid required field list.
func TestToolSchemaContract(t *testing.T) {
	cfg := Config{EnableCompaction: true, EnableGuardrails: true, EnableVerifyGate: true}
	reg := BuildRegistry(t.TempDir(), cfg, nil)
	defer reg.Close()

	all := reg.All()
	if len(all) != 9 {
		t.Fatalf("expected 9 tools in full preset, got %d", len(all))
	}

	seen := make(map[string]bool)
	for _, tool := range all {
		name := tool.Name()
		if name == "" || seen[name] {
			t.Fatalf("duplicate or empty tool name: %q", name)
		}
		seen[name] = true

		def := tool.Definition()
		if strings.TrimSpace(def.Function.Description) == "" {
			t.Fatalf("tool %q has empty description", name)
		}
		props, ok := def.Function.Parameters["properties"].(map[string]any)
		if !ok || len(props) == 0 {
			t.Fatalf("tool %q has no properties schema", name)
		}
		for propName, raw := range props {
			propMap, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("tool %q property %q is not a map", name, propName)
			}
			if typ, _ := propMap["type"].(string); strings.TrimSpace(typ) == "" {
				t.Fatalf("tool %q property %q missing type", name, propName)
			}
			if desc, _ := propMap["description"].(string); strings.TrimSpace(desc) == "" {
				t.Fatalf("tool %q property %q missing description", name, propName)
			}
		}
		if req, ok := def.Function.Parameters["required"].([]string); ok {
			for _, r := range req {
				if _, exists := props[r]; !exists {
					t.Fatalf("tool %q required field %q not found in properties", name, r)
				}
			}
		}
	}
}

func TestLoopCircuitBreaker(t *testing.T) {
	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			makeToolTurn("1", "bash", `{"command":"false"}`),
			makeToolTurn("2", "bash", `{"command":"false"}`),
			makeToolTurn("3", "bash", `{"command":"false"}`), // blocked by repeated-error breaker
			makeToolTurn("4", "finish", `{"summary":"stopped after breaker"}`),
		},
	}
	cfg := Config{Model: "fake", MaxSteps: 10, EnableGuardrails: true}
	runner := &Runner{
		Client: client,
		Tools:  BuildRegistry(t.TempDir(), cfg, nil),
		Cfg:    cfg,
	}

	sum, err := runner.Run(context.Background(), "test loop breaker")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sum.LoopBreakerHits != 1 {
		t.Fatalf("expected 1 loop breaker hit, got %d", sum.LoopBreakerHits)
	}
	if !sum.Finished {
		t.Fatalf("expected finished=true")
	}
}

func TestLoopBreakerRepeatSuccess(t *testing.T) {
	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			makeToolTurn("1", "bash", `{"command":"echo same"}`),
			makeToolTurn("2", "bash", `{"command":"echo same"}`),
			makeToolTurn("3", "bash", `{"command":"echo same"}`),
			makeToolTurn("4", "bash", `{"command":"echo same"}`), // 4th identical call -> blocked
			makeToolTurn("5", "finish", `{"summary":"broke spin loop"}`),
		},
	}
	cfg := Config{Model: "fake", MaxSteps: 10, EnableGuardrails: true}
	runner := &Runner{
		Client: client,
		Tools:  BuildRegistry(t.TempDir(), cfg, nil),
		Cfg:    cfg,
	}

	sum, err := runner.Run(context.Background(), "test repeat success breaker")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sum.LoopBreakerHits != 1 {
		t.Fatalf("expected 1 loop breaker hit on repeated success, got %d", sum.LoopBreakerHits)
	}
}

func TestVerifyGateCatchesBashFileMutation(t *testing.T) {
	// Proves `bash` running `echo hello > out.txt` (exit_code=0) is detected as a workspace mutation,
	// so calling `finish` immediately afterward is BLOCKED until a read-only check runs!
	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			makeToolTurn("1", "bash", `{"command":"echo hello > out.txt"}`), // mutates workspace!
			makeToolTurn("2", "finish", `{"summary":"unverified"}`),         // MUST be rejected
			makeToolTurn("3", "bash", `{"command":"cat out.txt"}`),          // read-only passing check
			makeToolTurn("4", "finish", `{"summary":"verified"}`),           // now allowed
		},
	}
	cfg := Config{Model: "fake", MaxSteps: 10, EnableVerifyGate: true}
	runner := &Runner{
		Client: client,
		Tools:  BuildRegistry(t.TempDir(), cfg, nil),
		Cfg:    cfg,
	}

	sum, err := runner.Run(context.Background(), "test bash mutation verify gate")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sum.VerifyGateRejects != 1 {
		t.Fatalf("expected 1 verify gate reject after bash file write, got %d", sum.VerifyGateRejects)
	}
	if sum.FinalSummary != "verified" {
		t.Fatalf("unexpected final summary: %q", sum.FinalSummary)
	}
}

func TestVerifyGateBlocksAssistantStop(t *testing.T) {
	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			makeTextTurn("All done!"),                            // no tool call -> blocked
			makeToolTurn("2", "bash", `{"command":"echo pass"}`), // passing read-only verification
			makeTextTurn("Verified and done!"),                   // allowed
		},
	}
	cfg := Config{Model: "fake", MaxSteps: 10, EnableVerifyGate: true}
	runner := &Runner{
		Client: client,
		Tools:  BuildRegistry(t.TempDir(), cfg, nil),
		Cfg:    cfg,
	}

	sum, err := runner.Run(context.Background(), "test assistant_stop verify gate")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sum.VerifyGateRejects != 1 {
		t.Fatalf("expected 1 verify gate reject on assistant_stop, got %d", sum.VerifyGateRejects)
	}
	if !sum.Finished || sum.StopReason != "assistant_stop" {
		t.Fatalf("expected finished assistant_stop, got finished=%v reason=%q", sum.Finished, sum.StopReason)
	}
}

func TestProcessGroupTimeoutKill(t *testing.T) {
	cfg := Config{BashTimeout: 300 * time.Millisecond}
	reg := BuildRegistry(t.TempDir(), cfg, nil)

	start := time.Now()
	_, res := reg.Execute(context.Background(), 1, "bash", `{"command":"sleep 15 & wait"}`)
	elapsed := time.Since(start)

	if !res.TimedOut || res.ExitCode != 124 {
		t.Fatalf("expected TimedOut=true exit=124, got timedOut=%v exit=%d out=%q", res.TimedOut, res.ExitCode, res.Output)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("process group kill took too long (%s); child process likely leaked", elapsed)
	}
}

func TestObservationCompaction(t *testing.T) {
	cfg := Config{EnableCompaction: true, SpillDir: t.TempDir()}
	reg := BuildRegistry(t.TempDir(), cfg, nil)

	_, res := reg.Execute(context.Background(), 1, "bash", `{"command":"python3 -c 'print(\"HEAD_MARKER\"); print(\"line\\n\" * 4000); print(\"TAIL_ERROR_MARKER\")'"}`)
	if !res.Spilled {
		t.Fatalf("expected Spilled=true")
	}
	if !strings.Contains(res.Output, "full output saved to") {
		t.Fatalf("expected compacted output with spill file path, got len=%d", len(res.Output))
	}
	if !strings.Contains(res.Output, "HEAD_MARKER") || !strings.Contains(res.Output, "TAIL_ERROR_MARKER") {
		t.Fatalf("expected both head and tail markers preserved in compacted output")
	}
}

func TestGrepGlobWriteTools(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{EnableGuardrails: true, EnableVerifyGate: true}
	reg := BuildRegistry(dir, cfg, nil)

	// write_file
	_, wRes := reg.Execute(context.Background(), 1, "write_file", `{"path":"sub/hello.go","content":"package sub\nfunc Hello() string { return \"hi\" }\n"}`)
	if wRes.IsError || !wRes.Mutated {
		t.Fatalf("expected write_file success + mutated, got %+v", wRes)
	}
	if _, err := os.Stat(filepath.Join(dir, "sub/hello.go")); err != nil {
		t.Fatalf("written file missing: %v", err)
	}

	// glob_files
	_, glRes := reg.Execute(context.Background(), 2, "glob_files", `{"pattern":"*.go"}`)
	if glRes.IsError || !strings.Contains(glRes.Output, "hello.go") {
		t.Fatalf("expected glob_files to find hello.go, got %+v", glRes)
	}

	// grep_files
	_, grRes := reg.Execute(context.Background(), 3, "grep_files", `{"pattern":"func Hello"}`)
	if grRes.IsError || !strings.Contains(grRes.Output, "hello.go:2:") {
		t.Fatalf("expected grep_files to match line 2, got %+v", grRes)
	}
}

func TestLoopBreakerTimeoutDoesNotLockOut(t *testing.T) {
	// Regression test for the 36-turn lockout bug:
	// After 2 consecutive bash timeouts, the 3rd bash call is blocked ONCE with a hint,
	// and then the 4th bash call (a normal fast command) MUST be allowed through.
	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			makeToolTurn("1", "bash", `{"command":"sleep 5"}`),  // timeout #1
			makeToolTurn("2", "bash", `{"command":"sleep 6"}`),  // timeout #2
			makeToolTurn("3", "bash", `{"command":"sleep 7"}`),  // blocked ONCE by timeout breaker
			makeToolTurn("4", "bash", `{"command":"echo ok"}`),  // MUST pass (not locked out!)
			makeToolTurn("5", "finish", `{"summary":"recovered from timeout"}`),
		},
	}
	cfg := Config{Model: "fake", MaxSteps: 10, EnableGuardrails: true, BashTimeout: 200 * time.Millisecond}
	runner := &Runner{
		Client: client,
		Tools:  BuildRegistry(t.TempDir(), cfg, nil),
		Cfg:    cfg,
	}

	sum, err := runner.Run(context.Background(), "test timeout recovery")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sum.TimeoutCount != 2 {
		t.Fatalf("expected 2 timeouts, got %d", sum.TimeoutCount)
	}
	if sum.LoopBreakerHits != 1 {
		t.Fatalf("expected exactly 1 loop breaker hit (no permanent lockout), got %d", sum.LoopBreakerHits)
	}
	if !sum.Finished || sum.FinalSummary != "recovered from timeout" {
		t.Fatalf("expected clean recovery and finish, got %+v", sum)
	}
}

func TestBashRecoversFromRecreatedWorkDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	reg := BuildRegistry(dir, Config{}, nil)

	// Simulate an agent command deleting and recreating the working directory (new inode).
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, res := reg.Execute(context.Background(), 1, "bash", `{"command":"pwd"}`)
	if res.IsError || res.ExitCode != 0 {
		t.Fatalf("expected bash to recover after workdir recreate, got %+v", res)
	}

	// Even if directory is completely gone, should fall back cleanly instead of exit=-1.
	_ = os.RemoveAll(dir)
	_, res2 := reg.Execute(context.Background(), 2, "bash", `{"command":"echo alive"}`)
	if res2.IsError || res2.ExitCode != 0 || !strings.Contains(res2.Output, "alive") {
		t.Fatalf("expected fallback workdir to succeed, got %+v", res2)
	}
}

func TestBashTimeoutAlias(t *testing.T) {
	// Default timeout is 200ms, but caller passes alias "timeout": 3 (instead of "timeout_sec": 3).
	// A 500ms sleep must succeed instead of being killed at 200ms!
	reg := BuildRegistry(t.TempDir(), Config{BashTimeout: 200 * time.Millisecond}, nil)
	_, res := reg.Execute(context.Background(), 1, "bash", `{"command":"sleep 0.5 && echo ok","timeout":3}`)
	if res.TimedOut || res.IsError || !strings.Contains(res.Output, "ok") {
		t.Fatalf("expected 'timeout' alias to override 200ms default, got %+v", res)
	}
}

func TestOutputTruncatedGuard(t *testing.T) {
	// Simulate an 8K truncated JSON response (finish_reason == "length") followed by a clean recovery.
	truncTurn := &llm.ChatResponse{
		Usage: llm.Usage{
			PromptTokens:          1000,
			CompletionTokens:      8192,
			TotalTokens:           9192,
			PromptCacheHitTokens:  800,
			PromptCacheMissTokens: 200,
		},
	}
	truncTurn.Choices = append(truncTurn.Choices, struct {
		Message      llm.Message `json:"message"`
		FinishReason string      `json:"finish_reason"`
	}{
		Message: llm.Message{
			Role:    "assistant",
			Content: "HUGE_TRUNCATED_GARBAGE_" + strings.Repeat("x", 8000),
		},
		FinishReason: "length",
	})

	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			truncTurn,
			makeToolTurn("2", "bash", `{"command":"echo ok"}`),
			makeToolTurn("3", "finish", `{"summary":"recovered cleanly"}`),
		},
	}
	cfg := Config{Model: "deepseek-chat", MaxSteps: 10, EnableVerifyGate: true}
	runner := &Runner{
		Client: client,
		Tools:  BuildRegistry(t.TempDir(), cfg, nil),
		Cfg:    cfg,
	}

	sum, err := runner.Run(context.Background(), "test truncation guard")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if sum.TruncatedTurns != 1 {
		t.Fatalf("expected TruncatedTurns=1, got %d", sum.TruncatedTurns)
	}
	// Verify the 8K truncated garbage was NEVER appended into the next turn's prompt messages.
	for _, m := range client.reqs[1].Messages {
		if strings.Contains(m.Content, "HUGE_TRUNCATED_GARBAGE_") {
			t.Fatalf("truncated garbage message leaked into history!")
		}
	}
	if sum.CacheHitTokens != 800 || sum.EstimatedCostUSD <= 0 {
		t.Fatalf("expected cache hit & cost accounting populated, got hit=%d cost=%f", sum.CacheHitTokens, sum.EstimatedCostUSD)
	}
}

func TestPersistentShellPreservesCDAndEnv(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{EnableGuardrails: true, BashTimeout: 5 * time.Second}
	reg := BuildRegistry(dir, cfg, nil)
	defer reg.Close()

	// Step 1: create subdir, cd into it, export env var.
	_, r1 := reg.Execute(context.Background(), 1, "bash", `{"command":"mkdir -p nested/sub && cd nested/sub && export HARNESS_MAGIC=hello_42"}`)
	if r1.IsError || r1.ExitCode != 0 {
		t.Fatalf("step 1 failed: %+v", r1)
	}

	// Step 2: separate bash call MUST still be inside nested/sub AND see HARNESS_MAGIC.
	_, r2 := reg.Execute(context.Background(), 2, "bash", `{"command":"pwd && echo VAL=$HARNESS_MAGIC"}`)
	if r2.IsError || !strings.Contains(r2.Output, "nested/sub") || !strings.Contains(r2.Output, "VAL=hello_42") {
		t.Fatalf("persistent shell lost cd/env state: %+v", r2)
	}
}

func TestBackgroundTaskManagerWaitAndKill(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{EnableGuardrails: true}
	reg := BuildRegistry(dir, cfg, nil)
	defer reg.Close()

	// 1. Launch a 3s command in background (initial wait is 2s -> returns RUNNING task_01)
	_, startRes := reg.Execute(context.Background(), 1, "bash", `{"command":"echo booting; sleep 3; echo finished_ok","run_in_background":true}`)
	if startRes.IsError || !strings.Contains(startRes.Output, "task_01") {
		t.Fatalf("expected background task_01, got %+v", startRes)
	}

	// 2. Wait for task_01 to finish
	_, waitRes := reg.Execute(context.Background(), 2, "task_manage", `{"action":"wait","task_id":"task_01","wait_sec":5}`)
	if waitRes.IsError || !strings.Contains(waitRes.Output, "finished_ok") {
		t.Fatalf("expected task_01 to complete with finished_ok, got %+v", waitRes)
	}

	// 3. Launch a long-running task and kill it cleanly
	_, start2 := reg.Execute(context.Background(), 3, "bash", `{"command":"sleep 30","run_in_background":true}`)
	if start2.IsError || !strings.Contains(start2.Output, "task_02") {
		t.Fatalf("expected background task_02, got %+v", start2)
	}
	_, killRes := reg.Execute(context.Background(), 4, "task_manage", `{"action":"kill","task_id":"task_02"}`)
	if killRes.IsError || !strings.Contains(killRes.Output, "killed task_02") {
		t.Fatalf("expected kill task_02 ok, got %+v", killRes)
	}
}

func TestTodoWriteToolAndStore(t *testing.T) {
	cfg := Config{EnableGuardrails: true}
	reg := BuildRegistry(t.TempDir(), cfg, nil)
	defer reg.Close()

	_, res := reg.Execute(context.Background(), 1, "todo_write", `{"items":[{"id":"1","content":"inspect repo","status":"done"},{"id":"2","content":"fix bug and run tests","status":"in_progress"}]}`)
	if res.IsError || !strings.Contains(res.Output, "<active_todo_plan>") {
		t.Fatalf("todo_write failed: %+v", res)
	}
	if reg.TodoStore.PendingCount() != 1 {
		t.Fatalf("expected 1 pending item, got %d", reg.TodoStore.PendingCount())
	}
}

func TestPromptEmbedAndAgentsMD(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Always run pytest -q before finishing."), 0o644); err != nil {
		t.Fatal(err)
	}
	// 1. System prompt is strictly trusted/static: must NOT contain untrusted repo AGENTS.md or subagent guide when disabled.
	sysPrompt := buildSystemPrompt(Config{EnableGuardrails: true, EnableSubagents: false})
	for _, want := range []string{"Autonomy & Persistence", "Reasoning Protocol", "Evidence-Based Verification", "Runtime & Tool Guidelines"} {
		if !strings.Contains(sysPrompt, want) {
			t.Fatalf("expected system prompt to contain %q", want)
		}
	}
	if strings.Contains(sysPrompt, "Always run pytest -q") {
		t.Fatalf("system prompt must NOT inline untrusted AGENTS.md")
	}
	if strings.Contains(sysPrompt, "Sub-Agent Delegation") {
		t.Fatalf("system prompt must NOT include Sub-Agent Delegation when EnableSubagents=false")
	}

	// 2. When EnableSubagents=true, system prompt includes When to Use / When NOT to Use delegation guide.
	sysSub := buildSystemPrompt(Config{EnableGuardrails: true, EnableSubagents: true})
	if !strings.Contains(sysSub, "Sub-Agent Delegation") || !strings.Contains(sysSub, "When NOT to Use") {
		t.Fatalf("expected Sub-Agent Delegation rules when EnableSubagents=true")
	}

	// 3. AGENTS.md is isolated into the initial user prompt under <project-instructions>.
	userPrompt := buildInitialUserPrompt(dir, "fix bug #1", Config{EnableGuardrails: true})
	if !strings.Contains(userPrompt, `<project-instructions source="AGENTS.md">`) || !strings.Contains(userPrompt, "Always run pytest -q") || !strings.Contains(userPrompt, "<user-task>") {
		t.Fatalf("expected isolated project-instructions and user-task in user prompt, got: %s", userPrompt)
	}

	// 4. Readonly sub-agent gets its own isolated system prompt (no root bash/subagent leakage).
	subSys := buildSystemPrompt(Config{SubagentDepth: 1, SubagentMode: "readonly", SubagentRole: "Explorer"})
	if !strings.Contains(subSys, "strictly READ-ONLY") || strings.Contains(subSys, "Sub-Agent Delegation") {
		t.Fatalf("expected isolated readonly sub-agent system prompt, got: %s", subSys)
	}
}

func TestReadOnlyStagnationNudge(t *testing.T) {
	// 6 consecutive read-only bash calls with no file edits should inject [HARNESS PROGRESS NUDGE] before step 7.
	client := &fakeLLM{
		turns: []*llm.ChatResponse{
			makeToolTurn("1", "bash", `{"command":"echo 1"}`),
			makeToolTurn("2", "bash", `{"command":"echo 2"}`),
			makeToolTurn("3", "bash", `{"command":"echo 3"}`),
			makeToolTurn("4", "bash", `{"command":"echo 4"}`),
			makeToolTurn("5", "bash", `{"command":"echo 5"}`),
			makeToolTurn("6", "bash", `{"command":"echo 6"}`),
			makeToolTurn("7", "bash", `{"command":"echo 7"}`),
			makeToolTurn("8", "bash", `{"command":"echo 8"}`),
			makeToolTurn("9", "bash", `{"command":"echo 9"}`),
			makeToolTurn("10", "bash", `{"command":"echo 10"}`),
			makeToolTurn("11", "bash", `{"command":"echo 11"}`),
			makeToolTurn("12", "bash", `{"command":"echo 12"}`),
			makeToolTurn("13", "finish", `{"summary":"done after nudge"}`),
		},
	}
	cfg := Config{Model: "fake", MaxSteps: 18, EnableGuardrails: true}
	runner := &Runner{
		Client: client,
		Tools:  BuildRegistry(t.TempDir(), cfg, nil),
		Cfg:    cfg,
	}

	sum, err := runner.Run(context.Background(), "test stagnation nudge")
	if err != nil || !sum.Finished {
		t.Fatalf("unexpected result: sum=%+v err=%v", sum, err)
	}
	foundNudge := false
	for _, m := range client.reqs[12].Messages {
		if strings.Contains(m.Content, "[HARNESS PROGRESS NUDGE]") {
			foundNudge = true
			break
		}
	}
	if !foundNudge {
		t.Fatalf("expected [HARNESS PROGRESS NUDGE] in step 13 prompt after 12 read-only turns")
	}
}
