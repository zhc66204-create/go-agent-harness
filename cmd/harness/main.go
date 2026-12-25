package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"go-agent-harness/internal/harness"
	"go-agent-harness/internal/llm"
)

func main() {
	var (
		model             = flag.String("model", envOr("HARNESS_MODEL", "deepseek-chat"), "Fast/default LLM model name")
		reasonModel       = flag.String("reason-model", envOr("HARNESS_REASON_MODEL", "deepseek-reasoner"), "Reasoning LLM model name for auto-routing / hot-swap")
		modelMode         = flag.String("model-mode", envOr("HARNESS_MODEL_MODE", "auto"), "Model routing mode: auto | fixed | always-reason")
		modelOverrideFile = flag.String("model-override-file", envOr("HARNESS_MODEL_OVERRIDE_FILE", "/tmp/harness_model.override"), "Optional file polled every step for live model hot-swap")
		baseURL           = flag.String("base-url", envOr("OPENAI_BASE_URL", "https://api.deepseek.com/v1"), "OpenAI-compatible API base URL")
		apiKey           = flag.String("api-key", envOr("OPENAI_API_KEY", ""), "API key")
		workDir          = flag.String("workdir", ".", "Working directory inside sandbox")
		task             = flag.String("task", "", "Task instruction (or pass via HARNESS_TASK env)")
		maxSteps         = flag.Int("max-steps", 100, "Safety-fuse max agent loop steps")
		maxTokens        = flag.Int("max-tokens", 800000, "Safety-fuse max total tokens per task")
		maxCostUSD       = flag.Float64("max-cost", 0.25, "Safety-fuse max estimated USD cost per task")
		stopMode         = flag.String("stop-mode", envOr("HARNESS_STOP_MODE", "adaptive"), "Termination strategy: adaptive | budget | fixed")
		timeout          = flag.Duration("timeout", 8*time.Minute, "Overall task timeout")
		traceOut         = flag.String("trace-out", "", "Optional JSONL trajectory log path")
		enableCompaction = flag.Bool("enable-compaction", false, "Exp 1: enable observation compaction & context compactor")
		compactionMode   = flag.String("compaction-mode", envOr("HARNESS_COMPACTION_MODE", "hybrid"), "Compaction strategy: hybrid | masking | rule | llm")
		enableGuardrails = flag.Bool("enable-guardrails", false, "Exp 2: enable 7-tool ACI & loop/timeout circuit breaker")
		enableVerifyGate = flag.Bool("enable-verify-gate", false, "Exp 3: enable workspace mutation tracking & verify-before-finish gate")
		enableSkills     = flag.Bool("enable-skills", os.Getenv("HARNESS_ENABLE_SKILLS") == "1", "Enable progressive-disclosure domain skills and bound deterministic local tools")
		skillMode        = flag.String("skill-mode", envOr("HARNESS_SKILL_MODE", ""), "Skill loading mode: none | hooks (event-driven domain-agnostic) | domain (legacy)")
		skillsDir        = flag.String("skills-dir", envOr("HARNESS_SKILLS_DIR", ""), "Optional external directory for hot-overriding domain skills")
		enableSubagents  = flag.Bool("enable-subagents", os.Getenv("HARNESS_ENABLE_SUBAGENTS") == "1", "Enable concurrent sub-agent fan-out tool (run_subagents)")
		subagentConc     = flag.Int("subagent-concurrency", 4, "Max concurrent sub-agents per batch")
		serveStdio       = flag.Bool("serve-stdio", false, "Run in External-Tool Conversational Mode over NDJSON stdin/stdout (e.g. tau2-bench)")
	)
	flag.Parse()

	if *apiKey == "" {
		fmt.Fprintln(os.Stderr, "error: --api-key (or OPENAI_API_KEY) is required")
		os.Exit(2)
	}
	taskText := *task
	if taskText == "" {
		taskText = os.Getenv("HARNESS_TASK")
	}
	if !*serveStdio && taskText == "" {
		fmt.Fprintln(os.Stderr, "error: --task (or HARNESS_TASK) is required")
		os.Exit(2)
	}

	// Gracefully catch SIGTERM/SIGINT (e.g. Harbor container timeout) so summary.json is always flushed.
	sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSig()
	ctx, cancel := context.WithTimeout(sigCtx, *timeout)
	defer cancel()

	// Resolve workdir to an absolute path so recreating the directory won't break relative "." chdir.
	absWorkDir, err := filepath.Abs(*workDir)
	if err != nil {
		absWorkDir = *workDir
	}

	cfg := harness.Config{
		Model:             *model,
		ReasonModel:       *reasonModel,
		ModelMode:         *modelMode,
		ModelOverrideFile: *modelOverrideFile,
		MaxSteps:          *maxSteps,
		MaxTokens:        *maxTokens,
		MaxCostUSD:       *maxCostUSD,
		TaskTimeout:      *timeout,
		StopMode:         *stopMode,
		EnableCompaction: *enableCompaction,
		CompactionMode:   *compactionMode,
		EnableGuardrails:       *enableGuardrails,
		EnableVerifyGate:       *enableVerifyGate,
		EnableSkills:           *enableSkills,
		SkillMode:              *skillMode,
		SkillsDir:              *skillsDir,
		EnableSubagents:        *enableSubagents,
		MaxSubagentConcurrency: *subagentConc,
		TracePath:              *traceOut,
	}

	client := llm.NewOpenAICompatClient(*baseURL, *apiKey)
	if *serveStdio {
		runner := &harness.Runner{
			Client: client,
			Cfg:    cfg,
		}
		if err := runner.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "harness serve-stdio error:", err)
			os.Exit(1)
		}
		return
	}

	reg := harness.BuildRegistry(absWorkDir, cfg, nil)
	runner := &harness.Runner{
		Client: client,
		Tools:  reg,
		Cfg:    cfg,
	}

	summary, err := runner.Run(ctx, taskText)
	out, _ := json.MarshalIndent(summary, "", "  ")
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintln(os.Stderr, "harness run error:", err)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
