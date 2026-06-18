// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"context"
	"math"
	"strings"
	"time"
)

// JitterMode selects how backoff delays are randomized.
type JitterMode int

const (
	// FullJitter (the default) draws each delay uniformly from
	// [0, cappedExponentialDelay], which is the most effective scheme for
	// avoiding synchronized retries across concurrently fanned-out callers.
	FullJitter JitterMode = iota
	// NoJitter uses the capped exponential delay directly.
	NoJitter
)

// RetryPolicy controls transient-failure handling for network-dependent gomote
// commands. The zero value is filled in with the values from DefaultRetryPolicy.
type RetryPolicy struct {
	// MaxAttempts is the total number of attempts (not counting only retries).
	MaxAttempts int
	// BaseDelay is the first backoff interval.
	BaseDelay time.Duration
	// MaxDelay caps the exponential backoff interval.
	MaxDelay time.Duration
	// Multiplier is the exponential growth factor between attempts.
	Multiplier float64
	// Jitter selects the randomization strategy.
	Jitter JitterMode
	// PerAttempt optionally bounds each individual attempt.
	PerAttempt time.Duration
	// Retryable classifies a failed result as transient (retryable) or not.
	// When nil, defaultRetryable is used.
	Retryable func(res RunResult, err error) bool
}

// DefaultRetryPolicy returns the policy applied when Config.Retry is the zero
// value: four attempts of full-jitter exponential backoff from 500ms to 30s.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: 4,
		BaseDelay:   500 * time.Millisecond,
		MaxDelay:    30 * time.Second,
		Multiplier:  2.0,
		Jitter:      FullJitter,
		Retryable:   defaultRetryable,
	}
}

// applyDefaults fills zero fields with their defaults in place.
func (p *RetryPolicy) applyDefaults() {
	d := DefaultRetryPolicy()
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = d.MaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = d.BaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = d.MaxDelay
	}
	if p.Multiplier <= 0 {
		p.Multiplier = d.Multiplier
	}
	if p.Retryable == nil {
		p.Retryable = d.Retryable
	}
}

// backoff sleeps before the next attempt (0-indexed), honoring the jitter mode
// and aborting immediately if the context is cancelled.
func (c *Client) backoff(ctx context.Context, attempt int) error {
	p := c.retry
	delay := float64(p.BaseDelay) * math.Pow(p.Multiplier, float64(attempt))
	if max := float64(p.MaxDelay); delay > max {
		delay = max
	}
	if p.Jitter == FullJitter {
		delay *= c.randFloat()
	}
	d := time.Duration(delay)
	c.log.Debug("gomote backoff", "attempt", attempt+1, "delay", d)
	return c.sleep(ctx, d)
}

// sleepCtx sleeps for d unless ctx is cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// transientStderr lists case-insensitive substrings that indicate a retryable,
// infrastructure-level failure rather than a genuine command result.
var transientStderr = []string{
	"connection refused",
	"connection reset",
	"timeout",
	"timed out",
	"i/o timeout",
	"temporarily unavailable",
	"try again",
	"no such host",
	"unavailable",
	"deadline exceeded",
	"eof",
	"503",
	"502",
	"too many requests",
}

// defaultRetryable treats only infrastructure-level failures as transient. A
// non-zero exit from the remote command itself (for example a failing test) is
// a real result and is not retried.
func defaultRetryable(res RunResult, err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(string(res.Stderr))
	for _, pat := range transientStderr {
		if strings.Contains(s, pat) {
			return true
		}
	}
	return false
}
