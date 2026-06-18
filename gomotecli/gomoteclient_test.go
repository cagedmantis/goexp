// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"
)

// fakeResp is a queued response for fakeRunner.
type fakeResp struct {
	stdout string
	stderr string
	code   int
	err    error
}

// fakeRunner records the argument vectors it is asked to run and replays a
// queued sequence of responses (the last response repeats once exhausted).
type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	envs  [][]string
	resp  []fakeResp
	idx   int
}

func (f *fakeRunner) run(_ context.Context, bin string, args, env []string) ([]byte, []byte, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{bin}, args...))
	f.envs = append(f.envs, env)
	r := f.resp[min(f.idx, len(f.resp)-1)]
	f.idx++
	return []byte(r.stdout), []byte(r.stderr), r.code, r.err
}

func (f *fakeRunner) lastArgs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// testClient builds a Client wired to the fake runner with retries that don't
// actually sleep and deterministic jitter.
func testClient(r runner) *Client {
	rp := RetryPolicy{}
	rp.applyDefaults()
	return &Client{
		bin:       "/usr/bin/gomote",
		source:    SourcePATH,
		retry:     rp,
		env:       []string{"HOME=/home/test", "GOMOTE_TOKEN=supersecret"},
		run:       r,
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		sleep:     func(context.Context, time.Duration) error { return nil },
		randFloat: func() float64 { return 0.5 },
		instances: make(map[string]string),
	}
}

func TestCreateBuildsArgsAndParsesID(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{{stdout: "user-gotip-linux-amd64-0\n"}}}
	c := testClient(f)

	in, err := c.Create(context.Background(), CreateOptions{
		BuilderType: "gotip-linux-amd64",
		SetUpEnv:    []EnvVar{{Key: "GOBIN", Value: "/tmp/bin"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if in.ID() != "user-gotip-linux-amd64-0" {
		t.Errorf("ID = %q", in.ID())
	}
	want := []string{"/usr/bin/gomote", "create", "-e", "GOBIN=/tmp/bin", "gotip-linux-amd64"}
	if got := f.lastArgs(); !reflect.DeepEqual(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
	if got := c.Info().ActiveInstances; len(got) != 1 || got[0] != in.ID() {
		t.Errorf("ActiveInstances = %v", got)
	}
}

func TestCreateRejectsInjection(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{{}}}
	c := testClient(f)
	if _, err := c.Create(context.Background(), CreateOptions{BuilderType: "evil; rm -rf /"}); err == nil {
		t.Fatal("expected error for malicious builder type")
	}
	if f.count() != 0 {
		t.Errorf("runner invoked %d times; must not execute on validation failure", f.count())
	}
}

func TestRunBuildsArgs(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{{stdout: "ok"}}}
	c := testClient(f)
	in := &Instance{id: "user-gotip-linux-amd64-0", builder: "gotip-linux-amd64", client: c}

	_, err := in.Run(context.Background(), RunOptions{
		Dir:     "tmp/sharded",
		Path:    []string{"$PATH", "/home/x/gobin"},
		Env:     []EnvVar{{Key: "GOBIN", Value: "/y"}},
		Command: "go",
		Args:    []string{"test", "-bench", "."},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{
		"/usr/bin/gomote", "run", "-dir", "tmp/sharded",
		"-path", "$PATH:/home/x/gobin", "-e", "GOBIN=/y",
		"user-gotip-linux-amd64-0", "go", "test", "-bench", ".",
	}
	if got := f.lastArgs(); !reflect.DeepEqual(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
}

func TestRunRejectsBadEnvKey(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{{}}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}
	_, err := in.Run(context.Background(), RunOptions{
		Command: "go",
		Env:     []EnvVar{{Key: "BAD KEY", Value: "x"}},
	})
	if err == nil {
		t.Fatal("expected error for invalid env key")
	}
	if f.count() != 0 {
		t.Errorf("runner invoked despite validation failure")
	}
}

func TestRunRequiresCommand(t *testing.T) {
	c := testClient(&fakeRunner{resp: []fakeResp{{}}})
	in := &Instance{id: "user-b-0", client: c}
	if _, err := in.Run(context.Background(), RunOptions{}); err == nil {
		t.Fatal("expected error when Command is empty")
	}
}

func TestRetryTransientThenSuccess(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{
		{stderr: "dial tcp: connection refused", code: 1, err: errors.New("exit 1")},
		{stdout: "done"},
	}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}

	res, err := in.Run(context.Background(), RunOptions{Command: "true"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if string(res.Stdout) != "done" {
		t.Errorf("stdout = %q", res.Stdout)
	}
	if f.count() != 2 {
		t.Errorf("attempts = %d, want 2", f.count())
	}
}

func TestNonTransientNotRetried(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{
		{stderr: "unknown builder type", code: 1, err: errors.New("exit 1")},
	}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}

	if _, err := in.Run(context.Background(), RunOptions{Command: "true"}); err == nil {
		t.Fatal("expected error")
	}
	if f.count() != 1 {
		t.Errorf("attempts = %d, want 1 (non-transient must not retry)", f.count())
	}
}

func TestRetryExhaustionReturnsCommandError(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{
		{stderr: "i/o timeout", code: 1, err: errors.New("exit 1")},
	}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}

	_, err := in.Run(context.Background(), RunOptions{Command: "true"})
	if err == nil {
		t.Fatal("expected error")
	}
	var ce *CommandError
	if !errors.As(err, &ce) {
		t.Fatalf("error type = %T, want *CommandError", err)
	}
	if ce.Stderr != "i/o timeout" {
		t.Errorf("CommandError.Stderr = %q", ce.Stderr)
	}
	if f.count() != c.retry.MaxAttempts {
		t.Errorf("attempts = %d, want %d", f.count(), c.retry.MaxAttempts)
	}
}

func TestCreateNotRetriedByDefault(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{
		{stderr: "connection refused", code: 1, err: errors.New("exit 1")},
	}}
	c := testClient(f)
	if _, err := c.Create(context.Background(), CreateOptions{BuilderType: "gotip-linux-amd64"}); err == nil {
		t.Fatal("expected error")
	}
	if f.count() != 1 {
		t.Errorf("Create attempts = %d, want 1 (leak guard)", f.count())
	}
}

func TestDestroyIdempotent(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{
		{stderr: "no such instance: user-b-0", code: 1, err: errors.New("exit 1")},
	}}
	c := testClient(f)
	c.track("user-b-0", "b")
	in := &Instance{id: "user-b-0", client: c}

	if err := in.Destroy(context.Background()); err != nil {
		t.Fatalf("Destroy should treat unknown instance as success: %v", err)
	}
	if got := c.Info().ActiveInstances; len(got) != 0 {
		t.Errorf("instance still tracked: %v", got)
	}
}

func TestContextCancellationNotRetried(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{
		{stderr: "connection refused", code: 1, err: errors.New("exit 1")},
	}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := in.Run(ctx, RunOptions{Command: "true"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if f.count() != 0 {
		t.Errorf("runner invoked %d times after pre-cancelled context", f.count())
	}
}

func TestBackoffFullJitterBounds(t *testing.T) {
	c := testClient(&fakeRunner{resp: []fakeResp{{}}})
	c.retry.BaseDelay = time.Second
	c.retry.Multiplier = 2
	c.retry.MaxDelay = 10 * time.Second

	var got time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error { got = d; return nil }

	// attempt 2 => base*2^2 = 4s cap; full jitter at randFloat=0.5 => 2s.
	c.randFloat = func() float64 { return 0.5 }
	if err := c.backoff(context.Background(), 2); err != nil {
		t.Fatal(err)
	}
	if got != 2*time.Second {
		t.Errorf("delay = %v, want 2s", got)
	}

	// Jitter must never exceed the cap.
	c.randFloat = func() float64 { return 1.0 }
	if err := c.backoff(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got > c.retry.MaxDelay {
		t.Errorf("delay %v exceeds MaxDelay %v", got, c.retry.MaxDelay)
	}
}

func TestRedactionInInfoAndArgs(t *testing.T) {
	c := testClient(&fakeRunner{resp: []fakeResp{{}}})
	for _, kv := range c.Info().Env {
		if kv == "GOMOTE_TOKEN=supersecret" {
			t.Errorf("secret leaked in Info().Env: %q", kv)
		}
	}
	args := redactArgs([]string{"create", "-e", "AUTH_TOKEN=abc", "-e", "GOBIN=/x", "builder"})
	want := []string{"create", "-e", "AUTH_TOKEN=***REDACTED***", "-e", "GOBIN=/x", "builder"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("redactArgs = %v, want %v", args, want)
	}
}

func TestParseInstanceID(t *testing.T) {
	out := []byte("# preparing\nuser-gotip-linux-amd64-0\n")
	id, err := parseInstanceID(out, "gotip-linux-amd64")
	if err != nil {
		t.Fatal(err)
	}
	if id != "user-gotip-linux-amd64-0" {
		t.Errorf("id = %q", id)
	}
	if _, err := parseInstanceID([]byte("nothing here\n"), "gotip-linux-amd64"); err == nil {
		t.Error("expected parse error for output without a matching instance")
	}
}
