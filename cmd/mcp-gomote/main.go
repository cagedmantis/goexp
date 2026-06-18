// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command mcp-gomote is a Model Context Protocol (MCP) server that bridges an
// LLM to the Go project's gomote remote build and test environment.
//
// It speaks JSON-RPC 2.0 over stdio (one JSON message per line) and exposes a
// small, security-reviewed set of tools: list_instances, create_instance,
// run_command, and download_file. All gomote interaction goes through the
// argc.dev/goexp/gomotecli package, which never invokes a shell.
//
// Diagnostics are written to stderr; stdout is reserved for the protocol.
//
// Configuration via environment variables:
//
//	GOMOTE_MCP_DOWNLOAD_DIR       directory downloads are confined to
//	                              (default: ./gomote-downloads)
//	GOMOTE_MCP_ALLOWED_BUILDERS   comma-separated builder-type allowlist
//	                              (default: any well-formed builder type)
//	GOMOTE_MCP_MAX_INSTANCES      max instances this server may create
//	                              (default: 8)
package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"argc.dev/goexp/gomotecli"
)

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
		DefaultTimeout: cfg.runTimeout,
		// AllowBootstrap stays false: require an authenticated gomote on PATH
		// rather than building one implicitly inside a server.
	})
	if err != nil {
		log.Error("failed to initialize gomote client", "err", err)
		os.Exit(1)
	}

	log.Info("mcp-gomote starting",
		"download_dir", cfg.downloadDir,
		"max_instances", cfg.maxInstances,
		"allowed_builders", cfg.allowedBuilders)

	srv := newServer(client, log, cfg)
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil &&
		!errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
		log.Error("server terminated", "err", err)
		os.Exit(1)
	}
}

func loadConfig() (serverConfig, error) {
	cfg := serverConfig{
		runTimeout:   5 * time.Minute,
		maxOutput:    64 * 1024,
		maxInstances: 8,
	}

	dir := os.Getenv("GOMOTE_MCP_DOWNLOAD_DIR")
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return cfg, err
		}
		dir = filepath.Join(wd, "gomote-downloads")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return cfg, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return cfg, err
	}
	cfg.downloadDir = abs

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
			return cfg, errors.New("GOMOTE_MCP_MAX_INSTANCES must be a non-negative integer")
		}
		cfg.maxInstances = n
	}

	return cfg, nil
}
