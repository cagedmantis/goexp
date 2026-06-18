// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"argc.dev/goexp/gomotecli"
)

// syncBuffer is a goroutine-safe io.Writer the server can write to while the
// test reads, keeping the race detector happy.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newTestServer wires a server to a dummy gomote binary that succeeds and prints
// nothing, so protocol behavior can be tested without real infrastructure.
func newTestServer(t *testing.T) *server {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "gomote")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	client, err := gomoteclient.New(context.Background(), gomoteclient.Config{BinaryPath: bin})
	if err != nil {
		t.Fatalf("gomoteclient.New: %v", err)
	}
	return newServer(client, slog.New(slog.NewTextHandler(io.Discard, nil)), serverConfig{
		downloadDir:  dir,
		runTimeout:   5 * time.Second,
		maxOutput:    1024,
		maxInstances: 4,
	})
}

func TestServerHandshakeAndTools(t *testing.T) {
	srv := newTestServer(t)
	in := strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_instances","arguments":{}}}`,
		"",
	}, "\n"))
	out := &syncBuffer{}
	_ = srv.Serve(context.Background(), in, out)

	resps := waitForResponses(t, out, 3)

	var initR struct {
		Result initializeResult `json:"result"`
	}
	mustUnmarshalID(t, resps, "1", &initR)
	if initR.Result.ServerInfo.Name != serverName {
		t.Errorf("serverInfo.name = %q, want %q", initR.Result.ServerInfo.Name, serverName)
	}
	if initR.Result.ProtocolVersion != "2024-11-05" {
		t.Errorf("protocolVersion = %q", initR.Result.ProtocolVersion)
	}

	var listR struct {
		Result toolsListResult `json:"result"`
	}
	mustUnmarshalID(t, resps, "2", &listR)
	got := map[string]bool{}
	for _, td := range listR.Result.Tools {
		got[td.Name] = true
	}
	for _, want := range []string{"list_instances", "create_instance", "run_command", "download_file"} {
		if !got[want] {
			t.Errorf("tools/list missing %q", want)
		}
	}

	var callR struct {
		Result callToolResult `json:"result"`
	}
	mustUnmarshalID(t, resps, "3", &callR)
	if len(callR.Result.Content) == 0 || !strings.Contains(callR.Result.Content[0].Text, "No active") {
		t.Errorf("unexpected list_instances result: %+v", callR.Result)
	}
}

func TestServerUnknownTool(t *testing.T) {
	srv := newTestServer(t)
	in := strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"rm_rf","arguments":{}}}` + "\n")
	out := &syncBuffer{}
	_ = srv.Serve(context.Background(), in, out)

	resps := waitForResponses(t, out, 1)
	var r struct {
		Error *rpcError `json:"error"`
	}
	mustUnmarshalID(t, resps, "7", &r)
	if r.Error == nil || r.Error.Code != codeInvalidParams {
		t.Fatalf("expected invalid-params error, got %+v", r.Error)
	}
}

func TestConfinePath(t *testing.T) {
	base := t.TempDir()
	for _, bad := range []string{"../escape", "/etc/passwd", "a/../../escape", "x\x00y", ""} {
		if _, err := confinePath(base, bad); err == nil {
			t.Errorf("confinePath accepted unsafe %q", bad)
		}
	}
	got, err := confinePath(base, "sub/dir/out.tar.gz")
	if err != nil {
		t.Fatalf("confinePath rejected a valid path: %v", err)
	}
	if !strings.HasPrefix(got, base+string(filepath.Separator)) {
		t.Errorf("confined path %q not under base %q", got, base)
	}
}

func waitForResponses(t *testing.T, out *syncBuffer, n int) map[string]json.RawMessage {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		lines := nonEmptyLines(out.String())
		if len(lines) >= n {
			byID := map[string]json.RawMessage{}
			for _, l := range lines {
				var probe struct {
					ID json.RawMessage `json:"id"`
				}
				if json.Unmarshal(l, &probe) == nil {
					byID[string(probe.ID)] = l
				}
			}
			return byID
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d responses, want %d:\n%s", len(lines), n, out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func nonEmptyLines(s string) [][]byte {
	var out [][]byte
	for line := range strings.SplitSeq(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, []byte(line))
		}
	}
	return out
}

func mustUnmarshalID(t *testing.T, resps map[string]json.RawMessage, id string, v any) {
	t.Helper()
	raw, ok := resps[id]
	if !ok {
		t.Fatalf("no response for id %s", id)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("unmarshal id %s: %v", id, err)
	}
}
