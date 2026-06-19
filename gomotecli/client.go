// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"
)

// Source describes how a Client located its gomote binary.
type Source int

const (
	// SourceUnknown is the zero value and indicates the binary was not resolved.
	SourceUnknown Source = iota
	// SourceExplicit indicates Config.BinaryPath was used.
	SourceExplicit
	// SourcePATH indicates the binary was found via the PATH environment.
	SourcePATH
	// SourceBootstrap indicates the binary was built into the sandbox.
	SourceBootstrap
)

// String returns a human-readable name for the source.
func (s Source) String() string {
	switch s {
	case SourceExplicit:
		return "explicit"
	case SourcePATH:
		return "path"
	case SourceBootstrap:
		return "bootstrap"
	default:
		return "unknown"
	}
}

// Config configures a Client. The zero value is usable: it resolves gomote from
// PATH (or Config.BinaryPath), applies DefaultRetryPolicy, derives a curated
// subprocess environment, and discards log output. Bootstrapping is disabled
// unless AllowBootstrap is set.
type Config struct {
	// BinaryPath, if set, is an explicit path to a gomote binary. It is
	// validated and resolved to an absolute path. When empty, the client
	// resolves the binary from PATH and then, if AllowBootstrap is true,
	// bootstraps one into SandboxDir.
	BinaryPath string

	// SandboxDir is the directory used to build and cache a bootstrapped
	// gomote. When empty it defaults to <os.UserCacheDir>/gomoteclient.
	SandboxDir string

	// GomoteVersion is the module version installed during bootstrap, for
	// example a tag or pseudo-version of golang.org/x/build. When empty,
	// bootstrap resolves "@latest" (not reproducible; logged as a warning).
	GomoteVersion string

	// AllowBootstrap permits the client to download and build gomote when it
	// is not otherwise available. It defaults to false: a missing binary is
	// then a hard error rather than an implicit network build.
	AllowBootstrap bool

	// Server overrides the coordinator address (gomote's global -server flag,
	// for example "gomote.golang.org:443"). When empty, gomote's built-in
	// default is used. The value is validated to reject argument injection.
	Server string

	// Retry governs transient-failure handling. The zero value is replaced by
	// DefaultRetryPolicy; individual zero fields are filled with defaults.
	Retry RetryPolicy

	// Env is the explicit environment passed to the gomote subprocess. When
	// nil, a curated allowlist is derived from the host environment (see the
	// package documentation). Provide a value to fully control isolation.
	Env []string

	// DefaultTimeout bounds a single command attempt when neither the caller's
	// context nor RetryPolicy.PerAttempt sets a deadline. Zero means no
	// implicit deadline.
	DefaultTimeout time.Duration

	// Logger receives structured, secret-redacted diagnostics. When nil, logs
	// are discarded.
	Logger *slog.Logger
}

// Client is a concurrency-safe handle to a resolved gomote binary together with
// the policy used to invoke it. A Client is safe for use by multiple goroutines.
type Client struct {
	bin     string
	source  Source
	version string
	cfg     Config
	retry   RetryPolicy
	env     []string
	global  []string // global flags prepended ahead of every subcommand

	run       runner
	log       *slog.Logger
	sleep     func(context.Context, time.Duration) error
	randFloat func() float64

	mu        sync.Mutex
	instances map[string]string // instance ID -> builder type
}

// New resolves the gomote binary and returns a ready Client. Resolution order
// is Config.BinaryPath, then PATH, then bootstrap (only if Config.AllowBootstrap
// is set). New does not contact the coordinator. The provided context bounds the
// bootstrap build, if one occurs.
func New(ctx context.Context, cfg Config) (*Client, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	retry := cfg.Retry
	retry.applyDefaults()

	global, err := globalFlags(cfg)
	if err != nil {
		return nil, err
	}

	bin, src, version, err := resolveBinary(ctx, cfg, log)
	if err != nil {
		return nil, err
	}

	c := &Client{
		bin:       bin,
		source:    src,
		version:   version,
		cfg:       cfg,
		retry:     retry,
		env:       deriveEnv(cfg),
		global:    global,
		run:       execRunner{},
		log:       log,
		sleep:     sleepCtx,
		randFloat: rand.Float64,
		instances: make(map[string]string),
	}
	return c, nil
}

// Option configures a Client built by NewClient. Options are a thin, fluent
// alternative to constructing a Config literal; they compose left to right.
type Option func(*Config)

// WithBinaryPath pins an explicit gomote binary instead of resolving from PATH.
func WithBinaryPath(path string) Option { return func(c *Config) { c.BinaryPath = path } }

// WithServer overrides the coordinator address (the global -server flag).
func WithServer(addr string) Option { return func(c *Config) { c.Server = addr } }

// WithBootstrap enables building gomote from source when it is missing, pinning
// the given module version (empty resolves "@latest").
func WithBootstrap(version string) Option {
	return func(c *Config) {
		c.AllowBootstrap = true
		c.GomoteVersion = version
	}
}

// WithSandboxDir sets the directory used to cache a bootstrapped gomote.
func WithSandboxDir(dir string) Option { return func(c *Config) { c.SandboxDir = dir } }

// WithRetryPolicy installs a custom retry policy.
func WithRetryPolicy(p RetryPolicy) Option { return func(c *Config) { c.Retry = p } }

// WithDefaultTimeout bounds each command attempt when the caller sets no deadline.
func WithDefaultTimeout(d time.Duration) Option { return func(c *Config) { c.DefaultTimeout = d } }

// WithLogger directs structured, secret-redacted diagnostics to l.
func WithLogger(l *slog.Logger) Option { return func(c *Config) { c.Logger = l } }

// WithEnv sets the explicit subprocess environment, bypassing the curated allowlist.
func WithEnv(env []string) Option { return func(c *Config) { c.Env = env } }

// NewClient is the functional-options constructor: it assembles a Config from
// opts and delegates to New. It is equivalent to New with a Config literal and
// is provided for call sites that prefer a fluent style.
func NewClient(ctx context.Context, opts ...Option) (*Client, error) {
	var cfg Config
	for _, opt := range opts {
		opt(&cfg)
	}
	return New(ctx, cfg)
}

// globalFlags builds the validated global-flag vector prepended to every gomote
// invocation.
func globalFlags(cfg Config) ([]string, error) {
	var g []string
	if cfg.Server != "" {
		if err := validateFlagValue(cfg.Server); err != nil {
			return nil, fmt.Errorf("gomoteclient: invalid Server: %w", err)
		}
		g = append(g, "-server", cfg.Server)
	}
	return g, nil
}

// track records a live instance for telemetry and cleanup.
func (c *Client) track(id, builder string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.instances[id] = builder
}

// untrack removes an instance that has been destroyed.
func (c *Client) untrack(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.instances, id)
}

// deriveEnv builds the environment passed to the gomote subprocess. An explicit
// Config.Env wins; otherwise a curated allowlist plus any GOMOTE* variables are
// forwarded so the CLI can authenticate without leaking unrelated secrets.
func deriveEnv(cfg Config) []string {
	if cfg.Env != nil {
		return cfg.Env
	}
	keep := []string{
		"HOME", "PATH", "USER", "LOGNAME",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "no_proxy",
		"XDG_CONFIG_HOME",
	}
	env := allowlistEnv(keep)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOMOTE") {
			env = append(env, kv)
		}
	}
	return env
}

// allowlistEnv returns the host environment entries whose keys appear in keep,
// preserving order of the keep list.
func allowlistEnv(keep []string) []string {
	have := make(map[string]string, len(keep))
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			have[k] = v
		}
	}
	out := make([]string, 0, len(keep))
	for _, k := range keep {
		if v, ok := have[k]; ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}
