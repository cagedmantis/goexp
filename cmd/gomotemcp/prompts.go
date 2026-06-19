// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// registerPrompts wires reusable, agent-facing triage workflows onto the server.
// Prompts encode the correct tool-chaining order so the agent does not have to
// rediscover it each session.
func (s *srv) registerPrompts(server *mcp.Server) {
	server.AddPrompt(&mcp.Prompt{
		Name:        "triage_upstream_failure",
		Title:       "Triage an upstream Go failure",
		Description: "Step-by-step plan to reproduce and diagnose a Go failure on a real gomote buildlet, ending with cleanup.",
		Arguments: []*mcp.PromptArgument{
			{Name: "builder_type", Description: "Target builder, e.g. gotip-linux-amd64. Use gomote_list_builders if unsure.", Required: true},
			{Name: "package", Description: "Package whose tests are failing, e.g. runtime or ./src/...", Required: false},
			{Name: "issue", Description: "Issue number, URL, or a short description of the symptom.", Required: false},
		},
	}, s.promptTriage)

	server.AddPrompt(&mcp.Prompt{
		Name:        "benchmark_regression",
		Title:       "Investigate a performance regression",
		Description: "Plan to reproduce a suspected performance regression on a dedicated builder and capture comparable benchmark output.",
		Arguments: []*mcp.PromptArgument{
			{Name: "builder_type", Description: "Performance builder, e.g. gotip-linux-amd64_c2s16-perf.", Required: true},
			{Name: "package", Description: "Package to benchmark, e.g. encoding/json.", Required: true},
			{Name: "bench", Description: "go test -bench regexp selecting benchmarks (default '.').", Required: false},
		},
	}, s.promptBenchmark)
}

// userPrompt builds a single-user-message prompt result.
func userPrompt(desc, body string) (*mcp.GetPromptResult, error) {
	return &mcp.GetPromptResult{
		Description: desc,
		Messages: []*mcp.PromptMessage{{
			Role:    "user",
			Content: &mcp.TextContent{Text: body},
		}},
	}, nil
}

func arg(m map[string]string, k, def string) string {
	if v, ok := m[k]; ok && strings.TrimSpace(v) != "" {
		return v
	}
	return def
}

func (s *srv) promptTriage(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	a := req.Params.Arguments
	builder := arg(a, "builder_type", "<builder_type>")
	pkg := arg(a, "package", "the affected package")
	issue := arg(a, "issue", "the reported failure")

	var b strings.Builder
	fmt.Fprintf(&b, "Reproduce and triage %s on a gomote buildlet of type %q.\n\n", issue, builder)
	b.WriteString("Follow this plan, checking each step's output before continuing:\n\n")
	fmt.Fprintf(&b, "1. Call gomote_create_instance with builder_type %q. Record the returned instance_id and use it for every later step.\n", builder)
	b.WriteString("2. Call gomote_push to sync the Go checkout to the instance. If the build needs a bootstrap toolchain, call gomote_put_bootstrap first.\n")
	fmt.Fprintf(&b, "3. Call gomote_run_test for %s. Start without -v; add verbose and a -run regexp to narrow once you can reproduce the failure.\n", pkg)
	b.WriteString("4. If it reproduces, use gomote_list_files to locate logs, test output, or core dumps, then gomote_download to pull them for analysis. Use gomote_run for ad-hoc diagnostics (e.g. 'go env', 'go version').\n")
	b.WriteString("5. Summarize the root cause with the concrete evidence you gathered.\n")
	b.WriteString("6. Always finish by calling gomote_destroy_instance on the instance_id, even if the investigation failed.\n")
	return userPrompt("Triage workflow for "+builder, b.String())
}

func (s *srv) promptBenchmark(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	a := req.Params.Arguments
	builder := arg(a, "builder_type", "<builder_type>")
	pkg := arg(a, "package", "<package>")
	bench := arg(a, "bench", ".")

	var b strings.Builder
	fmt.Fprintf(&b, "Investigate a suspected performance regression in %s on builder %q.\n\n", pkg, builder)
	b.WriteString("Plan:\n\n")
	fmt.Fprintf(&b, "1. gomote_create_instance with builder_type %q (a perf host gives stable numbers). Record the instance_id.\n", builder)
	b.WriteString("2. gomote_push to sync the checkout you want to measure.\n")
	fmt.Fprintf(&b, "3. gomote_run_test on %s with these args via gomote_run instead, so you control flags: command 'go', args ['test', '-run', '^$', '-bench', %q, '-count', '10', '-benchmem', %q]. -run '^$' skips unit tests; -count 10 enables benchstat-quality samples.\n", pkg, bench, pkg)
	b.WriteString("4. gomote_download the benchmark output if you need to keep it, then repeat on a known-good checkout for comparison.\n")
	b.WriteString("5. Report the delta (ideally as benchstat input) and your conclusion.\n")
	b.WriteString("6. gomote_destroy_instance when done.\n")
	return userPrompt("Benchmark regression workflow for "+pkg, b.String())
}
