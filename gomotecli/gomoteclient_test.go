// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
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
	dirs  []string
	resp  []fakeResp
	idx   int
	// hook, if set, runs on each invocation before the response is returned,
	// allowing a test to simulate filesystem side effects (e.g. gettar writing
	// a tarball into the working directory).
	hook func(invocation)
}

func (f *fakeRunner) run(_ context.Context, bin string, inv invocation) ([]byte, []byte, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{bin}, inv.args...))
	f.envs = append(f.envs, inv.env)
	f.dirs = append(f.dirs, inv.dir)
	if f.hook != nil {
		f.hook(inv)
	}
	r := f.resp[min(f.idx, len(f.resp)-1)]
	f.idx++
	return []byte(r.stdout), []byte(r.stderr), r.code, r.err
}

func (f *fakeRunner) lastDir() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dirs[len(f.dirs)-1]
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
		"-path", "$PATH,/home/x/gobin", "-e", "GOBIN=/y",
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

func TestRunExtraFlags(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{{stdout: "ok"}}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}

	_, err := in.Run(context.Background(), RunOptions{
		System:     true,
		Debug:      true,
		Firewall:   true,
		BuilderEnv: "linux-amd64-race",
		Command:    "go",
		Args:       []string{"version"},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{
		"/usr/bin/gomote", "run", "-system", "-debug", "-firewall",
		"-builderenv", "linux-amd64-race", "user-b-0", "go", "version",
	}
	if got := f.lastArgs(); !reflect.DeepEqual(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
}

func TestGetRunsInTempDirAndMovesFile(t *testing.T) {
	const id = "user-gotip-linux-amd64-0"
	payload := []byte("tar-bytes")
	f := &fakeRunner{
		resp: []fakeResp{{}},
		// Simulate gomote gettar: write <id>.tar.gz into the working directory.
		hook: func(inv invocation) {
			if inv.dir == "" {
				t.Errorf("gettar must run in a private working directory, got empty dir")
				return
			}
			if err := os.WriteFile(filepath.Join(inv.dir, id+".tar.gz"), payload, 0o600); err != nil {
				t.Errorf("write fake tar: %v", err)
			}
		},
	}
	c := testClient(f)
	in := &Instance{id: id, client: c}

	out := filepath.Join(t.TempDir(), "download.tar.gz")
	if err := in.Get(context.Background(), GetOptions{Dir: "tmp", Output: out}); err != nil {
		t.Fatalf("Get: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if !reflect.DeepEqual(got, payload) {
		t.Errorf("output = %q, want %q", got, payload)
	}
	// The temp working directory must be cleaned up.
	if dir := f.lastDir(); dir != "" {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("temp dir %q not removed (stat err = %v)", dir, err)
		}
	}
	args := f.lastArgs()
	want := []string{"/usr/bin/gomote", "gettar", "-dir", "tmp", id}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
}

func TestPutMode(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{{}}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}
	if err := in.Put(context.Background(), PutOptions{Source: "local", Dest: "remote", Mode: 0o755}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	want := []string{"/usr/bin/gomote", "put", "-mode", "0755", "user-b-0", "local", "remote"}
	if got := f.lastArgs(); !reflect.DeepEqual(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
}

func TestLsAndRemoveAndPing(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{{stdout: "a\nb\n"}}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}

	lines, err := in.Ls(context.Background(), LsOptions{Dir: "go/src", Recursive: true, Digest: true, Skip: []string{"x", "y"}})
	if err != nil {
		t.Fatalf("Ls: %v", err)
	}
	if !reflect.DeepEqual(lines, []string{"a", "b"}) {
		t.Errorf("lines = %v", lines)
	}
	wantLs := []string{"/usr/bin/gomote", "ls", "-R", "-d", "-skip", "x,y", "user-b-0", "go/src"}
	if got := f.lastArgs(); !reflect.DeepEqual(got, wantLs) {
		t.Errorf("ls args = %v, want %v", got, wantLs)
	}

	if err := in.Remove(context.Background(), "a", "b/c"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	wantRm := []string{"/usr/bin/gomote", "rm", "user-b-0", "a", "b/c"}
	if got := f.lastArgs(); !reflect.DeepEqual(got, wantRm) {
		t.Errorf("rm args = %v, want %v", got, wantRm)
	}

	if err := in.Remove(context.Background()); err == nil {
		t.Error("Remove with no paths must error")
	}

	if err := in.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestServerGlobalFlagPrepended(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{{stdout: "ok"}}}
	c := testClient(f)
	c.global = []string{"-server", "staging.example:443"}
	in := &Instance{id: "user-b-0", client: c}

	if _, err := in.Run(context.Background(), RunOptions{Command: "true"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{"/usr/bin/gomote", "-server", "staging.example:443", "run", "user-b-0", "true"}
	if got := f.lastArgs(); !reflect.DeepEqual(got, want) {
		t.Errorf("args = %v, want %v", got, want)
	}
}

func TestErrInstanceNotFound(t *testing.T) {
	f := &fakeRunner{resp: []fakeResp{
		{stderr: "rpc error: no such instance", code: 1, err: errors.New("exit 1")},
	}}
	c := testClient(f)
	in := &Instance{id: "user-b-0", client: c}
	err := in.Ping(context.Background())
	if !errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("err = %v, want ErrInstanceNotFound", err)
	}
	var ce *CommandError
	if !errors.As(err, &ce) {
		t.Errorf("error should still unwrap to *CommandError, got %T", err)
	}
}

func TestBuilderTypeValidate(t *testing.T) {
	if err := BuilderType("gotip-linux-amd64").Validate(); err != nil {
		t.Errorf("valid builder rejected: %v", err)
	}
	if err := BuilderType("evil; rm -rf /").Validate(); err == nil {
		t.Error("malicious builder type accepted")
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
