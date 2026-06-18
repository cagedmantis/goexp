// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// RunResult holds the captured output of a single gomote command invocation.
type RunResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// CommandError reports a failed gomote invocation. It preserves the captured
// stderr from the CLI and unwraps to the underlying os/exec error, so callers
// can use errors.As to inspect *exec.ExitError.
type CommandError struct {
	// Args is the (secret-redacted) argument vector that was executed.
	Args []string
	// ExitCode is the process exit code, or -1 if the process did not start.
	ExitCode int
	// Stderr is the captured standard error of the command.
	Stderr string
	// Err is the underlying execution error.
	Err error
}

// Error implements error, including the redacted command and stderr tail.
func (e *CommandError) Error() string {
	msg := fmt.Sprintf("gomoteclient: command failed (exit %d): %s",
		e.ExitCode, strings.Join(e.Args, " "))
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += ": " + s
	}
	return msg
}

// Unwrap returns the underlying execution error.
func (e *CommandError) Unwrap() error { return e.Err }

// runner executes a single, already-validated command. The production
// implementation uses os/exec; tests inject a fake to assert on the argument
// vector and to simulate transient failures.
type runner interface {
	run(ctx context.Context, bin string, args, env []string) (stdout, stderr []byte, code int, err error)
}

// execRunner runs commands via os/exec. It never uses a shell.
type execRunner struct{}

func (execRunner) run(ctx context.Context, bin string, args, env []string) (stdout, stderr []byte, code int, err error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se
	err = cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return so.Bytes(), se.Bytes(), code, err
}

// execRetry runs args, applying the retry policy when retryable is true and the
// failure is classified as transient. Caller-context cancellation and timeouts
// always take precedence and are never retried.
func (c *Client) execRetry(ctx context.Context, retryable bool, args []string) (RunResult, error) {
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}

	attempts := 1
	if retryable {
		attempts = c.retry.MaxAttempts
	}

	var res RunResult
	var lastErr error
	for attempt := 0; ; attempt++ {
		actx, cancel := c.attemptContext(ctx)
		so, se, code, runErr := c.run.run(actx, c.bin, args, c.env)
		if cancel != nil {
			cancel()
		}
		res = RunResult{Stdout: so, Stderr: se, ExitCode: code}
		if runErr == nil {
			return res, nil
		}
		lastErr = &CommandError{
			Args:     redactArgs(args),
			ExitCode: code,
			Stderr:   string(se),
			Err:      runErr,
		}
		c.log.Debug("gomote command failed",
			"attempt", attempt+1, "exit", code, "args", redactArgs(args))

		// Caller cancellation/timeout wins and is never retried.
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if attempt+1 >= attempts {
			break
		}
		if !c.retry.Retryable(res, runErr) {
			break
		}
		if err := c.backoff(ctx, attempt); err != nil {
			return res, err
		}
	}
	return res, lastErr
}

// attemptContext derives a per-attempt context honoring RetryPolicy.PerAttempt
// or, failing that, Config.DefaultTimeout when the caller set no deadline.
func (c *Client) attemptContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.retry.PerAttempt > 0 {
		return context.WithTimeout(ctx, c.retry.PerAttempt)
	}
	if c.cfg.DefaultTimeout > 0 {
		if _, ok := ctx.Deadline(); !ok {
			return context.WithTimeout(ctx, c.cfg.DefaultTimeout)
		}
	}
	return ctx, nil
}

var secretKeyRe = regexp.MustCompile(`(?i)(token|secret|password|passwd|api[_-]?key|auth|credential)`)

// redactArgs masks the value of any "-e KEY=VALUE" pair whose key looks like a
// secret, so command logging and error messages do not leak credentials.
func redactArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i+1 < len(out); i++ {
		if out[i] != "-e" {
			continue
		}
		if k, v, ok := strings.Cut(out[i+1], "="); ok && v != "" && secretKeyRe.MatchString(k) {
			out[i+1] = k + "=***REDACTED***"
		}
	}
	return out
}
