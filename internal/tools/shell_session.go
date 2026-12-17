package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type pipeChunk struct {
	data string
	err  error
}

// PersistentShell maintains a single long-lived interactive bash process across tool calls,
// preserving working directory (cd), exported environment variables, and activated virtualenvs.
// Commands are delimited via a random sentinel marker; timeouts send SIGINT first and
// cleanly respawn the shell on hard hang without leaking child process groups.
type PersistentShell struct {
	WorkDir         string
	MaxCaptureBytes int

	mu       sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	outCh    chan pipeChunk
	alive    bool
	leftover string
}

func NewPersistentShell(workDir string, maxCaptureBytes int) *PersistentShell {
	if maxCaptureBytes <= 0 {
		maxCaptureBytes = 2 << 20
	}
	return &PersistentShell{
		WorkDir:         workDir,
		MaxCaptureBytes: maxCaptureBytes,
	}
}

func (s *PersistentShell) ensureStartedLocked() error {
	if s.alive && s.cmd != nil && s.stdin != nil {
		return nil
	}
	return s.startLocked()
}

func (s *PersistentShell) startLocked() error {
	s.killLocked()

	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create shell output pipe: %w", err)
	}

	cmd := exec.Command("bash", "--norc", "--noprofile")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Dir = safeWorkDir(s.WorkDir)
	cmd.Stdout = pw
	cmd.Stderr = pw

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return fmt.Errorf("create shell stdin pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = stdin.Close()
		return fmt.Errorf("start persistent bash: %w", err)
	}
	// Close parent's write end so pr sees EOF if bash exits.
	_ = pw.Close()

	outCh := make(chan pipeChunk, 64)
	go func() {
		defer close(outCh)
		defer pr.Close()
		buf := make([]byte, 4096)
		for {
			n, rerr := pr.Read(buf)
			if n > 0 {
				outCh <- pipeChunk{data: string(buf[:n])}
			}
			if rerr != nil {
				outCh <- pipeChunk{err: rerr}
				return
			}
		}
	}()

	s.cmd = cmd
	s.stdin = stdin
	s.outCh = outCh
	s.alive = true
	s.leftover = ""
	return nil
}

func (s *PersistentShell) killLocked() {
	if s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		_ = s.cmd.Wait()
	}
	s.cmd = nil
	s.alive = false
	s.leftover = ""
}

// Close shuts down the persistent shell process group cleanly.
func (s *PersistentShell) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.killLocked()
}

// Run executes a command inside the persistent bash session with dual timeouts:
//   - hardTimeout: absolute wall-clock limit for the command
//   - idleTimeout: max silence duration with zero output (resets on every output chunk)
func (s *PersistentShell) Run(ctx context.Context, command string, hardTimeout, idleTimeout time.Duration) ExecResult {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureStartedLocked(); err != nil {
		return ExecResult{
			Output:   fmt.Sprintf("exit_code=-1\n[harness shell start error]: %v", err),
			ExitCode: -1,
			IsError:  true,
		}
	}

	// If the shell's current directory was deleted out from under it (stale inode), recover to safeWorkDir.
	tok := randomHex(8)
	sentinelPrefix := fmt.Sprintf("__HARNESS_DONE_%s_", tok)
	sentinelRe := regexp.MustCompile(regexp.QuoteMeta(sentinelPrefix) + `(-?\d+)__`)

	wrapped := fmt.Sprintf("if [ ! -d . ]; then cd %q 2>/dev/null || cd /; fi\n%s\n__HARNESS_EC=$?\nprintf '\\n%s%%d__\\n' \"$__HARNESS_EC\"\n",
		safeWorkDir(s.WorkDir), command, sentinelPrefix)

	if _, err := io.WriteString(s.stdin, wrapped); err != nil {
		// Shell died unexpectedly; respawn once and retry.
		if rerr := s.startLocked(); rerr != nil {
			return ExecResult{
				Output:   fmt.Sprintf("exit_code=-1\n[harness shell respawn error]: %v", rerr),
				ExitCode: -1,
				IsError:  true,
			}
		}
		if _, werr := io.WriteString(s.stdin, wrapped); werr != nil {
			return ExecResult{
				Output:   fmt.Sprintf("exit_code=-1\n[harness shell write error]: %v", werr),
				ExitCode: -1,
				IsError:  true,
			}
		}
	}

	if hardTimeout <= 0 {
		hardTimeout = 60 * time.Second
	}
	if idleTimeout <= 0 || idleTimeout > hardTimeout {
		idleTimeout = hardTimeout
	}

	hardCtx, cancelHard := context.WithTimeout(ctx, hardTimeout)
	defer cancelHard()

	idleTimer := time.NewTimer(idleTimeout)
	defer idleTimer.Stop()

	var buf bytes.Buffer
	truncated := false
	if s.leftover != "" {
		buf.WriteString(s.leftover)
		s.leftover = ""
	}

	for {
		// Check if sentinel already arrived.
		if loc := sentinelRe.FindStringSubmatchIndex(buf.String()); loc != nil {
			full := buf.String()
			codeStr := full[loc[2]:loc[3]]
			exitCode, _ := strconv.Atoi(codeStr)
			clean := strings.TrimRight(full[:loc[0]], "\r\n")
			if truncated {
				clean += "\n[harness capture limit reached: further output dropped]"
			}
			// Preserve any trailing bytes after the sentinel line.
			after := full[loc[1]:]
			s.leftover = strings.TrimLeft(after, "\r\n")
			return ExecResult{
				Output:   fmt.Sprintf("exit_code=%d\n%s", exitCode, clean),
				ExitCode: exitCode,
				IsError:  exitCode != 0,
			}
		}

		select {
		case ch, ok := <-s.outCh:
			if !ok || ch.err != nil {
				s.killLocked()
				out := buf.String()
				return ExecResult{
					Output:   fmt.Sprintf("exit_code=-1\n%s\n[harness shell exited unexpectedly; session will auto-restart on next bash call]", out),
					ExitCode: -1,
					IsError:  true,
				}
			}
			if ch.data != "" {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idleTimeout)

				if buf.Len() < s.MaxCaptureBytes {
					rem := s.MaxCaptureBytes - buf.Len()
					if len(ch.data) > rem {
						buf.WriteString(ch.data[:rem])
						truncated = true
					} else {
						buf.WriteString(ch.data)
					}
				} else {
					// Keep only tail window so sentinel detection still works even when output exceeded 2 MiB.
					truncated = true
					if len(ch.data) > 0 {
						s.leftover += ch.data
						if len(s.leftover) > 4096 {
							s.leftover = s.leftover[len(s.leftover)-4096:]
						}
						if loc := sentinelRe.FindStringSubmatchIndex(s.leftover); loc != nil {
							codeStr := s.leftover[loc[2]:loc[3]]
							exitCode, _ := strconv.Atoi(codeStr)
							s.leftover = ""
							clean := buf.String() + "\n[harness capture limit reached: middle output dropped]"
							return ExecResult{
								Output:   fmt.Sprintf("exit_code=%d\n%s", exitCode, clean),
								ExitCode: exitCode,
								IsError:  exitCode != 0,
							}
						}
					}
				}
			}

		case <-idleTimer.C:
			return s.handleTimeoutLocked(buf.String(), fmt.Sprintf("command produced no output for %s (idle timeout)", idleTimeout))

		case <-hardCtx.Done():
			return s.handleTimeoutLocked(buf.String(), fmt.Sprintf("command exceeded hard timeout %s", hardTimeout))
		}
	}
}

func (s *PersistentShell) handleTimeoutLocked(partial, reason string) ExecResult {
	// First try graceful SIGINT; then kill process group and mark for clean respawn.
	if s.cmd != nil && s.cmd.Process != nil {
		_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGINT)
		time.Sleep(150 * time.Millisecond)
	}
	s.killLocked()
	msg := fmt.Sprintf("exit_code=124\n%s\n[harness timeout]: %s; shell session reset (use run_in_background=true + task_manage for long builds/servers)", partial, reason)
	return ExecResult{
		Output:   msg,
		ExitCode: 124,
		IsError:  true,
		TimedOut: true,
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
