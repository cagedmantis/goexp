// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"argc.dev/goexp/gomotecli"
)

// --- tool argument shapes ---

type createArgs struct {
	BuilderType string `json:"builder_type"`
}

type runArgs struct {
	InstanceID string   `json:"instance_id"`
	Command    string   `json:"command"`
	Args       []string `json:"args"`
	Dir        string   `json:"dir"`
}

type downloadArgs struct {
	InstanceID string `json:"instance_id"`
	OutputPath string `json:"output_path"`
	RemoteDir  string `json:"remote_dir"`
}

// --- result helpers ---

func textResult(s string) callToolResult {
	return callToolResult{Content: []content{{Type: "text", Text: s}}}
}

func errorResult(s string) callToolResult {
	return callToolResult{Content: []content{{Type: "text", Text: s}}, IsError: true}
}

// fail logs the full error to stderr (never to the LLM) and returns a generic,
// non-revealing message. This keeps internal paths, local stderr, gomote auth
// details, and environment variables out of the model's context.
func (s *server) fail(public string, err error) callToolResult {
	s.log.Error(public, "err", err)
	return errorResult(public)
}

// --- handlers ---

func (s *server) toolListInstances(ctx context.Context, _ json.RawMessage) callToolResult {
	insts, err := s.client.List(ctx)
	if err != nil {
		return s.fail("failed to list instances", err)
	}
	if len(insts) == 0 {
		return textResult("No active gomote instances.")
	}
	var b strings.Builder
	for _, in := range insts {
		if in.Raw != "" {
			b.WriteString(in.Raw)
		} else {
			b.WriteString(in.ID)
		}
		b.WriteByte('\n')
	}
	return textResult(strings.TrimRight(b.String(), "\n"))
}

func (s *server) toolCreateInstance(ctx context.Context, raw json.RawMessage) callToolResult {
	var a createArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return errorResult("invalid arguments")
	}
	if err := validateBuilderType(a.BuilderType, s.cfg.allowedBuilders); err != nil {
		return errorResult(err.Error())
	}
	if s.cfg.maxInstances > 0 && s.created.Load() >= int64(s.cfg.maxInstances) {
		return errorResult(fmt.Sprintf("instance limit reached (%d); destroy an instance first", s.cfg.maxInstances))
	}
	inst, err := s.client.Create(ctx, gomoteclient.CreateOptions{BuilderType: gomoteclient.BuilderType(a.BuilderType)})
	if err != nil {
		return s.fail("failed to create instance", err)
	}
	s.created.Add(1)
	return textResult("Created instance: " + inst.ID())
}

func (s *server) toolRunCommand(ctx context.Context, raw json.RawMessage) callToolResult {
	var a runArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return errorResult("invalid arguments")
	}
	if err := validateInstanceID(a.InstanceID); err != nil {
		return errorResult(err.Error())
	}
	if err := validateCommand(a.Command, a.Args); err != nil {
		return errorResult(err.Error())
	}
	if a.Dir != "" {
		if err := validateToken(a.Dir); err != nil {
			return errorResult("invalid dir")
		}
	}
	inst, err := s.client.Instance(a.InstanceID)
	if err != nil {
		return errorResult("invalid instance_id")
	}

	res, err := inst.Run(ctx, gomoteclient.RunOptions{
		Dir:     a.Dir,
		Command: a.Command,
		Args:    a.Args,
	})
	if err != nil {
		// A non-zero remote exit is a legitimate result (ExitCode >= 0) and its
		// output is what the model asked for. Only a failure to start the
		// command (ExitCode < 0) is an infrastructure error worth hiding.
		if res.ExitCode < 0 {
			return s.fail("failed to run command on instance", err)
		}
	}
	return textResult(formatRun(res, s.cfg.maxOutput))
}

func (s *server) toolDownloadFile(ctx context.Context, raw json.RawMessage) callToolResult {
	var a downloadArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return errorResult("invalid arguments")
	}
	if err := validateInstanceID(a.InstanceID); err != nil {
		return errorResult(err.Error())
	}
	if a.RemoteDir != "" {
		if err := validateToken(a.RemoteDir); err != nil {
			return errorResult("invalid remote_dir")
		}
	}
	dest, err := confinePath(s.cfg.downloadDir, a.OutputPath)
	if err != nil {
		return errorResult(err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return s.fail("failed to prepare download directory", err)
	}
	inst, err := s.client.Instance(a.InstanceID)
	if err != nil {
		return errorResult("invalid instance_id")
	}
	if err := inst.Get(ctx, gomoteclient.GetOptions{Dir: a.RemoteDir, Output: dest}); err != nil {
		return s.fail("failed to download from instance", err)
	}

	var size int64
	if fi, statErr := os.Stat(dest); statErr == nil {
		size = fi.Size()
	}
	// Report the path relative to the download root so the absolute server path
	// is not disclosed.
	rel, _ := filepath.Rel(s.cfg.downloadDir, dest)
	return textResult(fmt.Sprintf("Downloaded %d bytes to %s", size, rel))
}

// formatRun renders a RunResult, capping each stream so a large remote output
// cannot blow up the model's context or be used to exhaust memory.
func formatRun(res gomoteclient.RunResult, maxOut int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit code: %d\n", res.ExitCode)
	writeSection(&b, "stdout", res.Stdout, maxOut)
	writeSection(&b, "stderr", res.Stderr, maxOut)
	return strings.TrimRight(b.String(), "\n")
}

func writeSection(b *strings.Builder, name string, data []byte, maxOut int) {
	if len(data) == 0 {
		return
	}
	truncated := false
	if maxOut > 0 && len(data) > maxOut {
		data = data[:maxOut]
		truncated = true
	}
	fmt.Fprintf(b, "--- %s ---\n", name)
	b.Write(data)
	b.WriteByte('\n')
	if truncated {
		fmt.Fprintf(b, "[output truncated to %d bytes]\n", maxOut)
	}
}

// buildToolDefs returns the MCP tool definitions advertised by tools/list.
func buildToolDefs() []toolDef {
	return []toolDef{
		{
			Name:        "list_instances",
			Description: "List the active gomote buildlet instances available to the configured credentials.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		},
		{
			Name:        "create_instance",
			Description: "Create a new gomote buildlet of the given builder type and return its instance ID.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"builder_type":{"type":"string","description":"The gomote builder type, e.g. gotip-linux-amd64."}},"required":["builder_type"],"additionalProperties":false}`),
		},
		{
			Name:        "run_command",
			Description: "Run a command on a gomote instance and return its stdout, stderr, and exit code. The command is executed directly (no shell); pass arguments as separate array elements.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"instance_id":{"type":"string"},"command":{"type":"string","description":"Program to execute on the instance (argv[0]); no shell is involved."},"args":{"type":"array","items":{"type":"string"},"description":"Arguments passed verbatim as separate tokens."},"dir":{"type":"string","description":"Working directory on the instance."}},"required":["instance_id","command"],"additionalProperties":false}`),
		},
		{
			Name:        "download_file",
			Description: "Download files from a gomote instance as a tar archive into the server's download directory. The output path is relative to that directory and cannot escape it.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"instance_id":{"type":"string"},"output_path":{"type":"string","description":"Destination file path, relative to the server's download directory."},"remote_dir":{"type":"string","description":"Optional remote directory to archive."}},"required":["instance_id","output_path"],"additionalProperties":false}`),
		},
	}
}
