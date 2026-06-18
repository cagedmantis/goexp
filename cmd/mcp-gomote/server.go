// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"argc.dev/goexp/gomotecli"
)

// toolHandler executes one MCP tool call. Operational failures are reported in
// the returned callToolResult (IsError), not as JSON-RPC protocol errors.
type toolHandler func(ctx context.Context, args json.RawMessage) callToolResult

// serverConfig holds the security-relevant limits and policy for the server.
type serverConfig struct {
	downloadDir     string        // root that download_file is confined to
	runTimeout      time.Duration // per-tool-call timeout
	maxOutput       int           // cap on bytes of command output returned
	maxInstances    int           // cap on instances this server may create
	allowedBuilders []string      // optional builder-type allowlist (empty = any)
}

// server is an MCP server bridging an LLM to the gomote client.
type server struct {
	client *gomoteclient.Client
	log    *slog.Logger
	cfg    serverConfig

	tools    map[string]toolHandler
	toolDefs []toolDef

	created atomic.Int64

	wmu sync.Mutex // serializes writes to out
	out *bufio.Writer

	imu      sync.Mutex                    // guards inflight
	inflight map[string]context.CancelFunc // request ID -> cancel
}

func newServer(client *gomoteclient.Client, log *slog.Logger, cfg serverConfig) *server {
	s := &server{
		client:   client,
		log:      log,
		cfg:      cfg,
		inflight: make(map[string]context.CancelFunc),
	}
	s.tools = map[string]toolHandler{
		"list_instances":  s.toolListInstances,
		"create_instance": s.toolCreateInstance,
		"run_command":     s.toolRunCommand,
		"download_file":   s.toolDownloadFile,
	}
	s.toolDefs = buildToolDefs()
	return s
}

// Serve runs the JSON-RPC loop over the given streams until in reaches EOF or
// ctx is cancelled. Requests are handled concurrently; writes are serialized.
func (s *server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	s.out = bufio.NewWriter(out)
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			s.dispatchLine(ctx, line)
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (s *server) dispatchLine(ctx context.Context, line []byte) {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		s.writeError(nil, codeParseError, "parse error")
		return
	}
	if req.JSONRPC != jsonRPCVersion {
		if !req.isNotification() {
			s.writeError(req.ID, codeInvalidRequest, "invalid request: jsonrpc must be \"2.0\"")
		}
		return
	}
	if req.isNotification() {
		s.handleNotification(&req)
		return
	}
	// Handle requests concurrently so a long-running run_command does not block
	// other calls or cancellation.
	go s.handleRequest(ctx, &req)
}

func (s *server) handleNotification(req *rpcRequest) {
	switch req.Method {
	case "notifications/initialized":
		// no-op
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(req.Params, &p) == nil {
			s.cancelInflight(string(p.RequestID))
		}
	default:
		s.log.Debug("ignoring unknown notification", "method", req.Method)
	}
}

func (s *server) handleRequest(ctx context.Context, req *rpcRequest) {
	switch req.Method {
	case "initialize":
		s.handleInitialize(req)
	case "ping":
		s.writeResult(req.ID, struct{}{})
	case "tools/list":
		s.writeResult(req.ID, toolsListResult{Tools: s.toolDefs})
	case "tools/call":
		s.handleToolCall(ctx, req)
	default:
		s.writeError(req.ID, codeMethodNotFound, "method not found: "+req.Method)
	}
}

func (s *server) handleInitialize(req *rpcRequest) {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(req.Params, &p)
	ver := p.ProtocolVersion
	if ver == "" {
		ver = protocolVersion
	}
	s.writeResult(req.ID, initializeResult{
		ProtocolVersion: ver,
		Capabilities:    capabilities{Tools: &toolsCapability{}},
		ServerInfo:      serverInfo{Name: serverName, Version: serverVersion},
	})
}

func (s *server) handleToolCall(ctx context.Context, req *rpcRequest) {
	var p callToolParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		s.writeError(req.ID, codeInvalidParams, "invalid params")
		return
	}
	h, ok := s.tools[p.Name]
	if !ok {
		s.writeError(req.ID, codeInvalidParams, "unknown tool: "+p.Name)
		return
	}

	callCtx, cancel := context.WithTimeout(ctx, s.cfg.runTimeout)
	defer cancel()
	idKey := string(req.ID)
	s.register(idKey, cancel)
	defer s.unregister(idKey)

	s.writeResult(req.ID, h(callCtx, p.Arguments))
}

func (s *server) register(id string, cancel context.CancelFunc) {
	s.imu.Lock()
	s.inflight[id] = cancel
	s.imu.Unlock()
}

func (s *server) unregister(id string) {
	s.imu.Lock()
	delete(s.inflight, id)
	s.imu.Unlock()
}

func (s *server) cancelInflight(id string) {
	s.imu.Lock()
	cancel := s.inflight[id]
	s.imu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *server) writeMessage(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		s.log.Error("failed to marshal response", "err", err)
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.out.Write(b)
	s.out.WriteByte('\n')
	if err := s.out.Flush(); err != nil {
		s.log.Error("failed to write response", "err", err)
	}
}

func (s *server) writeResult(id json.RawMessage, result any) {
	s.writeMessage(rpcResponse{JSONRPC: jsonRPCVersion, ID: id, Result: result})
}

func (s *server) writeError(id json.RawMessage, code int, msg string) {
	if id == nil {
		id = json.RawMessage("null")
	}
	s.writeMessage(rpcResponse{JSONRPC: jsonRPCVersion, ID: id, Error: &rpcError{Code: code, Message: msg}})
}
