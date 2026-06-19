// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command gomotemcp is a Model Context Protocol (MCP) server that bridges an
// autonomous coding agent to the Go project's gomote remote build-and-test
// service. It lets an agent provision a buildlet for a target GOOS/GOARCH,
// sync a Go checkout, run package tests and arbitrary commands, inspect and
// download artifacts, and tear the instance down again — the full loop needed
// to reproduce and triage an upstream Go failure on real hardware.
//
// It is built on the official MCP Go SDK (github.com/modelcontextprotocol/go-sdk)
// and speaks JSON-RPC 2.0 over stdio. All gomote interaction goes through the
// argc.dev/goexp/gomotecli package, which never invokes a shell.
//
// Diagnostics are written to stderr; stdout is reserved for the protocol.
//
// Configuration via environment variables:
//
//	GOMOTE_MCP_DOWNLOAD_DIR       directory downloads are confined to
//	                              (default: ./gomote-downloads)
//	GOMOTE_MCP_UPLOAD_DIR         directory uploads are sourced from, confined
//	                              (default: ./gomote-uploads)
//	GOMOTE_MCP_ALLOWED_BUILDERS   comma-separated builder-type allowlist
//	                              (default: any well-formed builder type)
//	GOMOTE_MCP_MAX_INSTANCES      max concurrent instances this server may hold
//	                              (default: 8; 0 disables creation)
//	GOMOTE_MCP_RUN_TIMEOUT        per-tool-call timeout, e.g. "10m"
//	                              (default: 5m)
//	GOMOTE_MCP_SERVER             override the gomote coordinator address
//	                              (default: gomote's built-in default)
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"argc.dev/goexp/gomotecli"
)

const (
	serverName    = "gomotemcp"
	serverVersion = "0.2.0"
)

// instructions is advertised to the client during initialization. It gives the
// agent a high-level map of the intended workflow so it chains tools correctly.
const instructions = `gomotemcp provisions and drives remote gomote buildlets for reproducing and triaging Go failures.

Typical workflow:
  1. gomote_list_builders        - discover valid target builder types (GOOS/GOARCH).
  2. gomote_create_instance      - create a buildlet for the chosen builder_type.
  3. gomote_push                 - sync your Go checkout (GOROOT) to the instance.
     gomote_put_bootstrap        - (some hosts) install the bootstrap toolchain first.
  4. gomote_run_test / gomote_run - build and run tests or arbitrary commands.
  5. gomote_list_files / gomote_download - inspect and pull artifacts, logs, core dumps.
  6. gomote_destroy_instance     - always destroy instances when finished; they are a shared, finite resource.

Instances expire on their own; if a tool reports "instance not found", create a fresh one.`

func main() {
	// stdout is the protocol channel; all logging must go to stderr.
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := loadConfig()
	if err != nil {
		log.Error("invalid configuration", "err", err)
		os.Exit(1)
	}

	client, err := gomoteclient.New(ctx, gomoteclient.Config{
		Logger:         log,
		Server:         cfg.server,
		DefaultTimeout: cfg.runTimeout,
		// AllowBootstrap stays false: require an authenticated gomote on PATH
		// rather than building one implicitly inside a server.
	})
	if err != nil {
		log.Error("failed to initialize gomote client", "err", err)
		os.Exit(1)
	}

	s := &srv{client: client, log: log, cfg: cfg}

	server := mcp.NewServer(
		&mcp.Implementation{Name: serverName, Version: serverVersion, Title: "Go gomote"},
		&mcp.ServerOptions{Instructions: instructions, Logger: log},
	)
	s.registerTools(server)
	s.registerResources(server)
	s.registerPrompts(server)

	log.Info("gomotemcp starting",
		"download_dir", cfg.downloadDir,
		"upload_dir", cfg.uploadDir,
		"max_instances", cfg.maxInstances,
		"allowed_builders", cfg.allowedBuilders)

	err = server.Run(ctx, &mcp.StdioTransport{})

	// On shutdown, surface any instances still held so they are not silently
	// leaked. We deliberately do not auto-destroy: a disconnect may be transient
	// and an active buildlet may hold a debugging session the user wants to keep.
	if active := client.Info().ActiveInstances; len(active) > 0 {
		log.Warn("server exiting with active gomote instances still alive",
			"instances", active,
			"hint", "destroy them with 'gomote destroy <id>' if no longer needed")
	}

	if err != nil && ctx.Err() == nil {
		log.Error("server terminated", "err", err)
		os.Exit(1)
	}
}

// serverConfig holds the security-relevant limits and policy for the server.
type serverConfig struct {
	downloadDir     string        // root that gomote_download is confined to
	uploadDir       string        // root that gomote_upload_tar sources from
	server          string        // optional gomote coordinator override
	runTimeout      time.Duration // per-tool-call timeout
	maxOutput       int           // cap on bytes of command output returned
	maxInstances    int           // cap on concurrent instances this server holds
	allowedBuilders []string      // optional builder-type allowlist (empty = any)
}

func loadConfig() (serverConfig, error) {
	cfg := serverConfig{
		runTimeout:   5 * time.Minute,
		maxOutput:    64 * 1024,
		maxInstances: 8,
	}

	var err error
	if cfg.downloadDir, err = confinedDir("GOMOTE_MCP_DOWNLOAD_DIR", "gomote-downloads"); err != nil {
		return cfg, err
	}
	if cfg.uploadDir, err = confinedDir("GOMOTE_MCP_UPLOAD_DIR", "gomote-uploads"); err != nil {
		return cfg, err
	}

	cfg.server = strings.TrimSpace(os.Getenv("GOMOTE_MCP_SERVER"))
	if cfg.server != "" {
		if err := validateToken(cfg.server); err != nil {
			return cfg, fmt.Errorf("GOMOTE_MCP_SERVER: %w", err)
		}
	}

	if v := os.Getenv("GOMOTE_MCP_ALLOWED_BUILDERS"); v != "" {
		for p := range strings.SplitSeq(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				cfg.allowedBuilders = append(cfg.allowedBuilders, p)
			}
		}
	}

	if v := os.Getenv("GOMOTE_MCP_MAX_INSTANCES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("GOMOTE_MCP_MAX_INSTANCES must be a non-negative integer")
		}
		cfg.maxInstances = n
	}

	if v := os.Getenv("GOMOTE_MCP_RUN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return cfg, fmt.Errorf("GOMOTE_MCP_RUN_TIMEOUT must be a positive Go duration, e.g. 10m")
		}
		cfg.runTimeout = d
	}

	return cfg, nil
}

// confinedDir resolves a directory from env (or a working-directory default),
// makes it absolute, and ensures it exists.
func confinedDir(env, def string) (string, error) {
	dir := os.Getenv(env)
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(wd, def)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	return abs, nil
}
