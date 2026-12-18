package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ValidateArgsMiddleware verifies that rawArgs is a JSON object containing all required fields.
func ValidateArgsMiddleware() Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context, tc *ToolCallContext) ExecResult {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(tc.RawArgs), &parsed); err != nil || parsed == nil {
				tc.BlockedBy = "validate_args"
				return ExecResult{
					Output:    fmt.Sprintf("error: invalid JSON arguments for tool %q: %v", tc.Tool.Name(), err),
					ExitCode:  1,
					IsError:   true,
					BlockedBy: "validate_args",
				}
			}

			params := tc.Tool.Definition().Function.Parameters
			if reqRaw, ok := params["required"]; ok {
				if reqList, ok := reqRaw.([]string); ok {
					for _, key := range reqList {
						val, exists := parsed[key]
						if !exists || val == nil {
							tc.BlockedBy = "validate_args"
							return ExecResult{
								Output:    fmt.Sprintf("error: missing required parameter %q for tool %q", key, tc.Tool.Name()),
								ExitCode:  1,
								IsError:   true,
								BlockedBy: "validate_args",
							}
						}
					}
				}
			}
			return next(ctx, tc)
		}
	}
}

// LoopBreakerConfig tunes the 3 circuit-breaker rules.
type LoopBreakerConfig struct {
	MaxErrorStreak   int // block after N consecutive errors with identical tool+args (default 2)
	MaxRepeatSuccess int // block after N consecutive identical successful calls (default 3)
	MaxTimeoutStreak int // block after N consecutive timeouts on the same tool (default 2)
	OnHit            func(reason string)
}

// LoopBreakerMiddleware blocks stuck error loops, spin-repeat loops, and consecutive timeout loops.
func LoopBreakerMiddleware(cfg LoopBreakerConfig) Middleware {
	if cfg.MaxErrorStreak <= 0 {
		cfg.MaxErrorStreak = 2
	}
	if cfg.MaxRepeatSuccess <= 0 {
		cfg.MaxRepeatSuccess = 3
	}
	if cfg.MaxTimeoutStreak <= 0 {
		cfg.MaxTimeoutStreak = 2
	}

	var (
		mu             sync.Mutex
		errorStreak    = make(map[string]int)
		timeoutStreak  = make(map[string]int)
		lastSuccessSig string
		repeatSuccess  int
	)

	return func(next Handler) Handler {
		return func(ctx context.Context, tc *ToolCallContext) ExecResult {
			sig := callSignature(tc.Tool.Name(), tc.RawArgs)

			mu.Lock()
			errCnt := errorStreak[sig]
			toCnt := timeoutStreak[tc.Tool.Name()]
			repCnt := 0
			if sig == lastSuccessSig {
				repCnt = repeatSuccess
			}
			mu.Unlock()

			if errCnt >= cfg.MaxErrorStreak {
				mu.Lock()
				errorStreak[sig] = 0
				mu.Unlock()
				tc.BlockedBy = "loop_breaker_error"
				if cfg.OnHit != nil {
					cfg.OnHit("repeated_error")
				}
				return ExecResult{
					Output:    "[HARNESS LOOP BREAKER] Blocked repeated failing tool call. Inspect workspace state or try a different approach instead of retrying identical failing arguments.",
					ExitCode:  1,
					IsError:   true,
					BlockedBy: tc.BlockedBy,
				}
			}

			if repCnt >= cfg.MaxRepeatSuccess {
				// Reset counter after blocking ONCE so the agent is nudged without permanent lockout.
				mu.Lock()
				repeatSuccess = 0
				lastSuccessSig = ""
				mu.Unlock()
				tc.BlockedBy = "loop_breaker_repeat"
				if cfg.OnHit != nil {
					cfg.OnHit("repeated_success")
				}
				return ExecResult{
					Output:    "[HARNESS LOOP BREAKER] Blocked repeated identical tool call with no new arguments. Move forward with editing, testing, or calling finish instead of re-running the same query.",
					ExitCode:  1,
					IsError:   true,
					BlockedBy: tc.BlockedBy,
				}
			}

			if toCnt >= cfg.MaxTimeoutStreak && tc.Tool.Name() == "bash" {
				// Allow through ONLY if the model explicitly raised timeout_sec (or timeout alias) > 60.
				var bashArgs struct {
					TimeoutSec int `json:"timeout_sec"`
					Timeout    int `json:"timeout"`
				}
				_ = json.Unmarshal([]byte(tc.RawArgs), &bashArgs)
				reqSec := bashArgs.TimeoutSec
				if reqSec <= 0 {
					reqSec = bashArgs.Timeout
				}
				if reqSec <= 60 {
					// Reset streak after blocking ONCE so the agent is nudged without being permanently locked out.
					mu.Lock()
					timeoutStreak[tc.Tool.Name()] = 0
					mu.Unlock()
					tc.BlockedBy = "loop_breaker_timeout"
					if cfg.OnHit != nil {
						cfg.OnHit("repeated_timeout")
					}
					return ExecResult{
						Output:    "[HARNESS LOOP BREAKER] Blocked after consecutive bash timeouts. Either pass a larger timeout_sec (up to 300) for slow installs/builds, or change approach instead of repeating slow commands.",
						ExitCode:  124,
						IsError:   true,
						BlockedBy: tc.BlockedBy,
					}
				}
			}

			res := next(ctx, tc)

			mu.Lock()
			defer mu.Unlock()
			if res.TimedOut {
				timeoutStreak[tc.Tool.Name()]++
				errorStreak[sig]++
				lastSuccessSig = ""
				repeatSuccess = 0
			} else if res.IsError {
				timeoutStreak[tc.Tool.Name()] = 0
				errorStreak[sig]++
				lastSuccessSig = ""
				repeatSuccess = 0
			} else {
				timeoutStreak[tc.Tool.Name()] = 0
				delete(errorStreak, sig)
				if sig == lastSuccessSig {
					repeatSuccess++
				} else {
					lastSuccessSig = sig
					repeatSuccess = 1
				}
			}
			return res
		}
	}
}

// WorkspaceMutationMiddleware tracks whether a non-readonly tool actually modified files in WorkDir.
// This prevents bash commands like `cat > out.html` from bypassing the Verify-Before-Finish Gate.
func WorkspaceMutationMiddleware() Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context, tc *ToolCallContext) ExecResult {
			if tc.Tool.IsReadOnly() {
				return next(ctx, tc)
			}

			// Structured write tools directly declare mutation on success.
			if tc.Tool.Group() == "fs_write" {
				res := next(ctx, tc)
				if !res.IsError {
					tc.Mutated = true
					res.Mutated = true
				}
				return res
			}

			// For bash (or other mutating tools), take a lightweight directory fingerprint before & after.
			before := snapshotDir(tc.WorkDir)
			res := next(ctx, tc)
			after := snapshotDir(tc.WorkDir)
			if before != after {
				tc.Mutated = true
				res.Mutated = true
			}
			return res
		}
	}
}

// OutputCompactionMiddleware spills oversized tool outputs (> maxInlineBytes) to disk while preserving head + tail.
func OutputCompactionMiddleware(maxInlineBytes int, spillDir string) Middleware {
	if maxInlineBytes <= 0 {
		maxInlineBytes = 16384
	}
	if spillDir == "" {
		spillDir = "/tmp/harness_spill"
	}
	return func(next Handler) Handler {
		return func(ctx context.Context, tc *ToolCallContext) ExecResult {
			res := next(ctx, tc)
			if len(res.Output) <= maxInlineBytes {
				return res
			}
			res.Output = compactOutput(tc.Step, tc.Tool.Name(), res.Output, maxInlineBytes, spillDir)
			res.Spilled = true
			return res
		}
	}
}

func compactOutput(step int, toolName, out string, maxInlineBytes int, spillDir string) string {
	_ = os.MkdirAll(spillDir, 0o755)
	spillPath := filepath.Join(spillDir, fmt.Sprintf("step_%02d_%s.log", step, toolName))
	_ = os.WriteFile(spillPath, []byte(out), 0o644)

	lines := strings.Split(out, "\n")
	if len(lines) <= 50 {
		half := maxInlineBytes / 2
		if half <= 0 {
			half = 1024
		}
		if len(out) <= half*2 {
			return out
		}
		head := out[:half]
		tail := out[len(out)-half:]
		return fmt.Sprintf("%s\n\n... [omitted %d bytes; full output saved to %s — DO NOT `cat` this file; use read_file(start_line, end_line) or grep_files] ...\n\n%s",
			head, len(out)-half*2, spillPath, tail)
	}
	head := strings.Join(lines[:25], "\n")
	tail := strings.Join(lines[len(lines)-25:], "\n")
	return fmt.Sprintf("%s\n\n... [omitted %d lines (%d bytes); full output saved to %s — DO NOT `cat` this file; use read_file(start_line, end_line) or grep_files] ...\n\n%s",
		head, len(lines)-50, len(out), spillPath, tail)
}

func callSignature(name, args string) string {
	h := sha256.Sum256([]byte(name + "\x00" + strings.TrimSpace(args)))
	return hex.EncodeToString(h[:8])
}

func snapshotDir(dir string) string {
	if dir == "" {
		return ""
	}
	h := sha256.New()
	count := 0
	const maxEntries = 5000
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() && (name == ".git" || name == "node_modules" || name == "__pycache__" || name == ".venv") {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		count++
		if count > maxEntries {
			return fs.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		fmt.Fprintf(h, "%s|%d|%d\n", rel, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))
}
