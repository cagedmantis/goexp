// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"argc.dev/goexp/gomotecli"
)

// newTestServer builds a server with a nil gomote client. The MCP-surface tests
// below only exercise registration, schemas, and prompts, none of which invoke
// the client, so a nil client is safe and keeps the tests hermetic (no gomote).
func newTestServer(t *testing.T) *mcp.Server {
	t.Helper()
	s := &srv{
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		cfg: serverConfig{
			downloadDir:  t.TempDir(),
			uploadDir:    t.TempDir(),
			runTimeout:   time.Minute,
			maxOutput:    1024,
			maxInstances: 8,
		},
	}
	server := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: serverVersion}, &mcp.ServerOptions{Instructions: instructions})
	s.registerTools(server)
	s.registerResources(server)
	s.registerPrompts(server)
	return server
}

// connect wires an in-memory client session to server.
func connect(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func TestToolsRegisteredWithSchemas(t *testing.T) {
	cs := connect(t, newTestServer(t))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	byName := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		byName[tool.Name] = tool
	}

	want := []string{
		"gomote_list_builders", "gomote_list_instances", "gomote_create_instance",
		"gomote_ping_instance", "gomote_destroy_instance", "gomote_push",
		"gomote_put_bootstrap", "gomote_upload_tar", "gomote_run", "gomote_run_test",
		"gomote_list_files", "gomote_remove_files", "gomote_download",
	}
	for _, n := range want {
		if _, ok := byName[n]; !ok {
			t.Errorf("missing tool %q", n)
		}
	}

	// create_instance must require builder_type and describe it.
	create := byName["gomote_create_instance"]
	if create == nil {
		t.Fatal("gomote_create_instance not registered")
	}
	schema := schemaMap(t, create.InputSchema)
	req := toStringSlice(schema["required"])
	if !slices.Contains(req, "builder_type") {
		t.Errorf("builder_type must be required, got required=%v", req)
	}
	if slices.Contains(req, "setup") {
		t.Errorf("setup must be optional, got required=%v", req)
	}
	props, _ := schema["properties"].(map[string]any)
	bt, _ := props["builder_type"].(map[string]any)
	if desc, _ := bt["description"].(string); desc == "" {
		t.Error("builder_type is missing a description")
	}
	// Strict schema: no arbitrary extra fields from the agent.
	if ap, ok := schema["additionalProperties"].(bool); !ok || ap {
		t.Errorf("additionalProperties should be false, got %v", schema["additionalProperties"])
	}

	// A read-only tool must carry the read-only annotation.
	if a := byName["gomote_list_instances"].Annotations; a == nil || !a.ReadOnlyHint {
		t.Error("gomote_list_instances should be annotated read-only")
	}
	// destroy must be annotated destructive + idempotent.
	if a := byName["gomote_destroy_instance"].Annotations; a == nil || a.DestructiveHint == nil || !*a.DestructiveHint || !a.IdempotentHint {
		t.Error("gomote_destroy_instance should be destructive + idempotent")
	}
}

func TestRequiredOperandsAreRequired(t *testing.T) {
	cs := connect(t, newTestServer(t))
	res, _ := cs.ListTools(context.Background(), nil)
	want := map[string]string{
		"gomote_run":           "command",
		"gomote_run_test":      "packages",
		"gomote_remove_files":  "paths",
		"gomote_download":      "output_path",
		"gomote_upload_tar":    "local_path",
		"gomote_ping_instance": "instance_id",
	}
	for _, tool := range res.Tools {
		field, ok := want[tool.Name]
		if !ok {
			continue
		}
		req := toStringSlice(schemaMap(t, tool.InputSchema)["required"])
		if !slices.Contains(req, field) {
			t.Errorf("%s must require %q, got %v", tool.Name, field, req)
		}
	}
}

func TestPromptsRegistered(t *testing.T) {
	cs := connect(t, newTestServer(t))
	res, err := cs.ListPrompts(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	names := map[string]bool{}
	for _, p := range res.Prompts {
		names[p.Name] = true
	}
	for _, n := range []string{"triage_upstream_failure", "benchmark_regression"} {
		if !names[n] {
			t.Errorf("missing prompt %q", n)
		}
	}

	// The triage prompt must render the chained tool names in order.
	got, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "triage_upstream_failure",
		Arguments: map[string]string{"builder_type": "gotip-linux-amd64", "package": "runtime"},
	})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if len(got.Messages) == 0 {
		t.Fatal("prompt returned no messages")
	}
	body := textOf(t, got.Messages[0].Content)
	for _, want := range []string{"gomote_create_instance", "gomote_push", "gomote_run_test", "gomote_destroy_instance", "gotip-linux-amd64", "runtime"} {
		if !strings.Contains(body, want) {
			t.Errorf("triage prompt missing %q\n%s", want, body)
		}
	}
}

func TestResourcesRegistered(t *testing.T) {
	cs := connect(t, newTestServer(t))
	res, err := cs.ListResources(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListResources: %v", err)
	}
	uris := map[string]bool{}
	for _, r := range res.Resources {
		uris[r.URI] = true
	}
	for _, u := range []string{uriInstances, uriBuilders} {
		if !uris[u] {
			t.Errorf("missing resource %q", u)
		}
	}
}

// --- pure-function unit tests (no gomote, no SDK) ---

func TestConfinePath(t *testing.T) {
	base := t.TempDir()
	if _, err := confinePath(base, "sub/out.tar.gz"); err != nil {
		t.Errorf("valid relative path rejected: %v", err)
	}
	for _, bad := range []string{"../escape", "/etc/passwd", "a/../../b", "x\ny"} {
		if _, err := confinePath(base, bad); err == nil {
			t.Errorf("confinePath accepted traversal/illegal input %q", bad)
		}
	}
}

func TestValidatePathArg(t *testing.T) {
	for _, ok := range []string{".", "./...", "go/src", "fmt"} {
		if err := validatePathArg(ok); err != nil {
			t.Errorf("validatePathArg(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "-rf", "-system", "x\x00y"} {
		if err := validatePathArg(bad); err == nil {
			t.Errorf("validatePathArg(%q) = nil, want error", bad)
		}
	}
}

func TestValidateBuilderTypeAllowlist(t *testing.T) {
	if err := validateBuilderType("gotip-linux-amd64", nil); err != nil {
		t.Errorf("valid builder rejected: %v", err)
	}
	if err := validateBuilderType("evil; rm -rf /", nil); err == nil {
		t.Error("malicious builder accepted")
	}
	allow := []string{"gotip-linux-amd64"}
	if err := validateBuilderType("gotip-darwin-arm64", allow); err == nil {
		t.Error("builder outside allowlist accepted")
	}
}

func TestFormatRunTruncates(t *testing.T) {
	s := &srv{cfg: serverConfig{maxOutput: 4}}
	out := s.formatRun(gomoteclient.RunResult{Stdout: []byte("abcdef")})
	if out.Stdout != "abcd" || !out.Truncated {
		t.Errorf("formatRun = %+v, want truncated stdout 'abcd'", out)
	}
	out = s.formatRun(gomoteclient.RunResult{Stdout: []byte("ok"), ExitCode: 2})
	if out.Truncated || out.ExitCode != 2 {
		t.Errorf("formatRun = %+v, want exit 2, not truncated", out)
	}
}

// --- helpers ---

func schemaMap(t *testing.T, raw any) map[string]any {
	t.Helper()
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	return m
}

func toStringSlice(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func textOf(t *testing.T, c mcp.Content) string {
	t.Helper()
	tc, ok := c.(*mcp.TextContent)
	if !ok {
		t.Fatalf("content is %T, want *mcp.TextContent", c)
	}
	return tc.Text
}
