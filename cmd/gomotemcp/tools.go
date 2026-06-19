// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"argc.dev/goexp/gomotecli"
)

// srv carries the dependencies and policy shared by every tool, resource, and
// prompt handler. It is safe for concurrent use: gomotecli.Client is concurrency
// safe and srv holds no mutable state of its own.
type srv struct {
	client *gomoteclient.Client
	log    *slog.Logger
	cfg    serverConfig
}

func ptr[T any](v T) *T { return &v }

// callCtx applies the per-call timeout to ctx.
func (s *srv) callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.cfg.runTimeout)
}

// fail logs the full (possibly sensitive) error to stderr and returns a generic,
// non-revealing error for the model. Internal paths, gomote auth details, and
// environment variables therefore never reach the agent's context. A missing
// instance is mapped to actionable guidance, which contains no secrets.
func (s *srv) fail(public string, err error) error {
	if errors.Is(err, gomoteclient.ErrInstanceNotFound) {
		return errors.New("instance not found; it may have expired or been destroyed — create a new one with gomote_create_instance")
	}
	s.log.Error(public, "err", err)
	return errors.New(public)
}

// text wraps a human-readable string and a typed structured value into a tool
// result. The SDK also auto-populates StructuredContent from out.
func text[T any](msg string, out T) (*mcp.CallToolResult, T, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, out, nil
}

// registerTools wires every tool and its JSON-schema-inferred handler onto the
// server. Schemas (including required fields and descriptions) are inferred from
// the input structs below; additionalProperties is false by default.
func (s *srv) registerTools(server *mcp.Server) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	destructiveIdem := &mcp.ToolAnnotations{DestructiveHint: ptr(true), IdempotentHint: true}
	mutating := &mcp.ToolAnnotations{DestructiveHint: ptr(false), IdempotentHint: true}

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_list_builders",
		Title:       "List builder types",
		Description: "List the gomote builder types (target GOOS/GOARCH + toolchain) the coordinator currently offers. Call this first to choose a valid builder_type for gomote_create_instance.",
		Annotations: readOnly,
	}, s.listBuilders)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_list_instances",
		Title:       "List active instances",
		Description: "List the gomote buildlet instances currently alive under the configured credentials.",
		Annotations: readOnly,
	}, s.listInstances)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_create_instance",
		Title:       "Create instance",
		Description: "Create a new gomote buildlet for the given builder_type and return its instance_id. Discover valid builder_type values with gomote_list_builders. After creating, run gomote_push (and gomote_put_bootstrap on some hosts) before building or testing. Always gomote_destroy_instance when finished.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false), IdempotentHint: false, OpenWorldHint: ptr(true)},
	}, s.createInstance)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_ping_instance",
		Title:       "Ping instance",
		Description: "Check that an instance is alive and reachable. Use it to keep an instance warm or to confirm it has not expired before a long operation.",
		Annotations: readOnly,
	}, s.pingInstance)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_destroy_instance",
		Title:       "Destroy instance",
		Description: "Destroy a gomote instance and release its resources. Idempotent: destroying an already-gone instance succeeds. Always call this when finished with an instance.",
		Annotations: destructiveIdem,
	}, s.destroyInstance)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_push",
		Title:       "Push GOROOT",
		Description: "Sync your local Go checkout (GOROOT) to the instance (gomote push). Run this after gomote_create_instance and before building or testing, whenever the instance must reflect your working tree.",
		Annotations: mutating,
	}, s.push)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_put_bootstrap",
		Title:       "Install bootstrap toolchain",
		Description: "Place the bootstrap Go toolchain on the instance (gomote putbootstrap). Some hosts require this before a from-source build; harmless if already present.",
		Annotations: mutating,
	}, s.putBootstrap)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_upload_tar",
		Title:       "Upload tar archive",
		Description: "Upload and extract a local .tar.gz onto the instance. The local path is relative to the server's upload directory and cannot escape it. Use this to seed a repository or fixtures the instance needs.",
		Annotations: mutating,
	}, s.uploadTar)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_run",
		Title:       "Run command",
		Description: "Run a command on the instance and return stdout, stderr, and exit code. No shell is involved: pass the program as command and each argument as a separate args element. A non-zero exit is returned as a normal result, not an error. Run gomote_push first if the command depends on your checkout.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
	}, s.run)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_run_test",
		Title:       "Run Go tests",
		Description: "Build and run 'go test' for one or more packages on the instance. Convenience wrapper over gomote_run that assembles the go test command. Run gomote_push first so the instance has your code.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
	}, s.runTest)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_list_files",
		Title:       "List remote files",
		Description: "List the contents of a directory on the instance (gomote ls). Useful for locating build output, logs, or core dumps before downloading them.",
		Annotations: readOnly,
	}, s.listFiles)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_remove_files",
		Title:       "Remove remote files",
		Description: "Delete files or directories on the instance (gomote rm). Pass '.' to clear the work directory. Destructive and irreversible.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)},
	}, s.removeFiles)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "gomote_download",
		Title:       "Download artifacts",
		Description: "Download files from the instance as a .tar.gz into the server's download directory (gomote gettar). Use after gomote_list_files to capture logs, test output, or core dumps. The output path is relative to the download directory and cannot escape it.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(false)},
	}, s.download)
}

// --- list_builders ---

type emptyInput struct{}

type listBuildersOutput struct {
	Builders []string `json:"builders" jsonschema:"the builder types offered by the coordinator"`
}

func (s *srv) listBuilders(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, listBuildersOutput, error) {
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	bts, err := s.client.BuilderTypes(ctx)
	if err != nil {
		return nil, listBuildersOutput{}, s.fail("failed to list builder types", err)
	}
	out := listBuildersOutput{Builders: make([]string, 0, len(bts))}
	for _, b := range bts {
		// When an allowlist is configured, only advertise permitted builders.
		if len(s.cfg.allowedBuilders) == 0 || slices.Contains(s.cfg.allowedBuilders, b.String()) {
			out.Builders = append(out.Builders, b.String())
		}
	}
	return text(strings.Join(out.Builders, "\n"), out)
}

// --- list_instances ---

type instanceView struct {
	ID  string `json:"id" jsonschema:"the instance identifier"`
	Raw string `json:"raw,omitempty" jsonschema:"the full status line as reported by gomote"`
}

type listInstancesOutput struct {
	Instances []instanceView `json:"instances" jsonschema:"the active gomote instances"`
}

func (s *srv) listInstances(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, listInstancesOutput, error) {
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	insts, err := s.client.List(ctx)
	if err != nil {
		return nil, listInstancesOutput{}, s.fail("failed to list instances", err)
	}
	out := listInstancesOutput{Instances: make([]instanceView, 0, len(insts))}
	var b strings.Builder
	for _, in := range insts {
		out.Instances = append(out.Instances, instanceView{ID: in.ID, Raw: in.Raw})
		if in.Raw != "" {
			b.WriteString(in.Raw)
		} else {
			b.WriteString(in.ID)
		}
		b.WriteByte('\n')
	}
	msg := strings.TrimRight(b.String(), "\n")
	if msg == "" {
		msg = "No active gomote instances."
	}
	return text(msg, out)
}

// --- create_instance ---

type createInput struct {
	BuilderType string `json:"builder_type" jsonschema:"the gomote builder type identifying the target GOOS/GOARCH and toolchain, e.g. 'gotip-linux-amd64'. Get valid values from gomote_list_builders."`
	Setup       bool   `json:"setup,omitempty" jsonschema:"if true, push GOROOT and build the Go toolchain on the new instance as part of creation"`
}

type createOutput struct {
	InstanceID  string `json:"instance_id" jsonschema:"the identifier of the created instance"`
	BuilderType string `json:"builder_type" jsonschema:"the builder type the instance was created from"`
}

func (s *srv) createInstance(ctx context.Context, _ *mcp.CallToolRequest, in createInput) (*mcp.CallToolResult, createOutput, error) {
	if err := validateBuilderType(in.BuilderType, s.cfg.allowedBuilders); err != nil {
		return nil, createOutput{}, err
	}
	if s.cfg.maxInstances == 0 {
		return nil, createOutput{}, errors.New("instance creation is disabled on this server")
	}
	if active := len(s.client.Info().ActiveInstances); active >= s.cfg.maxInstances {
		return nil, createOutput{}, fmt.Errorf("instance limit reached (%d active); destroy one with gomote_destroy_instance first", s.cfg.maxInstances)
	}

	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	inst, err := s.client.Create(ctx, gomoteclient.CreateOptions{
		BuilderType: gomoteclient.BuilderType(in.BuilderType),
		Setup:       in.Setup,
	})
	if err != nil {
		return nil, createOutput{}, s.fail("failed to create instance", err)
	}
	out := createOutput{InstanceID: inst.ID(), BuilderType: in.BuilderType}
	return text("Created instance: "+inst.ID(), out)
}

// --- ping / destroy / push / put_bootstrap ---

type instanceInput struct {
	InstanceID string `json:"instance_id" jsonschema:"the target gomote instance identifier"`
}

type statusOutput struct {
	InstanceID string `json:"instance_id" jsonschema:"the affected instance identifier"`
	Status     string `json:"status" jsonschema:"a short human-readable status, e.g. 'ok' or 'destroyed'"`
}

func (s *srv) instanceHandle(id string) (*gomoteclient.Instance, error) {
	if err := validateInstanceID(id); err != nil {
		return nil, err
	}
	return s.client.Instance(id)
}

func (s *srv) pingInstance(ctx context.Context, _ *mcp.CallToolRequest, in instanceInput) (*mcp.CallToolResult, statusOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, statusOutput{}, err
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	if err := inst.Ping(ctx); err != nil {
		return nil, statusOutput{}, s.fail("failed to ping instance", err)
	}
	return text("alive", statusOutput{InstanceID: in.InstanceID, Status: "ok"})
}

func (s *srv) destroyInstance(ctx context.Context, _ *mcp.CallToolRequest, in instanceInput) (*mcp.CallToolResult, statusOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, statusOutput{}, err
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	if err := inst.Destroy(ctx); err != nil {
		return nil, statusOutput{}, s.fail("failed to destroy instance", err)
	}
	return text("Destroyed instance: "+in.InstanceID, statusOutput{InstanceID: in.InstanceID, Status: "destroyed"})
}

func (s *srv) push(ctx context.Context, _ *mcp.CallToolRequest, in instanceInput) (*mcp.CallToolResult, statusOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, statusOutput{}, err
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	if err := inst.Push(ctx); err != nil {
		return nil, statusOutput{}, s.fail("failed to push GOROOT to instance", err)
	}
	return text("Pushed GOROOT to "+in.InstanceID, statusOutput{InstanceID: in.InstanceID, Status: "pushed"})
}

func (s *srv) putBootstrap(ctx context.Context, _ *mcp.CallToolRequest, in instanceInput) (*mcp.CallToolResult, statusOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, statusOutput{}, err
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	if err := inst.PutBootstrap(ctx); err != nil {
		return nil, statusOutput{}, s.fail("failed to install bootstrap toolchain", err)
	}
	return text("Installed bootstrap toolchain on "+in.InstanceID, statusOutput{InstanceID: in.InstanceID, Status: "bootstrapped"})
}

// --- run ---

type runInput struct {
	InstanceID string   `json:"instance_id" jsonschema:"the target gomote instance identifier"`
	Command    string   `json:"command" jsonschema:"the program to execute (argv[0]); no shell is involved"`
	Args       []string `json:"args,omitempty" jsonschema:"arguments passed verbatim as separate tokens"`
	Dir        string   `json:"dir,omitempty" jsonschema:"working directory on the instance, relative to the work dir"`
	System     bool     `json:"system,omitempty" jsonschema:"run in the system context rather than the work directory"`
}

type runOutput struct {
	ExitCode  int    `json:"exit_code" jsonschema:"the remote command's exit code; -1 means it failed to start"`
	Stdout    string `json:"stdout" jsonschema:"captured standard output, possibly truncated"`
	Stderr    string `json:"stderr" jsonschema:"captured standard error, possibly truncated"`
	Truncated bool   `json:"truncated" jsonschema:"true if stdout or stderr was truncated to the output cap"`
}

func (s *srv) run(ctx context.Context, _ *mcp.CallToolRequest, in runInput) (*mcp.CallToolResult, runOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, runOutput{}, err
	}
	if err := validateCommand(in.Command, in.Args); err != nil {
		return nil, runOutput{}, err
	}
	if in.Dir != "" {
		if err := validatePathArg(in.Dir); err != nil {
			return nil, runOutput{}, fmt.Errorf("invalid dir: %w", err)
		}
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	res, err := inst.Run(ctx, gomoteclient.RunOptions{
		Dir:     in.Dir,
		System:  in.System,
		Command: in.Command,
		Args:    in.Args,
	})
	// A non-zero remote exit (ExitCode >= 0) is a legitimate result whose output
	// is exactly what the agent asked for. Only a failure to start the command
	// (ExitCode < 0) is an infrastructure error worth hiding.
	if err != nil && res.ExitCode < 0 {
		return nil, runOutput{}, s.fail("failed to run command on instance", err)
	}
	out := s.formatRun(res)
	return text(runText(out), out)
}

// --- run_test ---

type runTestInput struct {
	InstanceID string   `json:"instance_id" jsonschema:"the target gomote instance identifier"`
	Packages   []string `json:"packages" jsonschema:"Go package patterns to test, e.g. ['fmt'] or ['./...']"`
	Run        string   `json:"run,omitempty" jsonschema:"value for go test -run: only run tests matching this regexp"`
	Verbose    bool     `json:"verbose,omitempty" jsonschema:"pass -v to go test"`
	Count      int      `json:"count,omitempty" jsonschema:"pass -count to go test (e.g. 1 to disable caching); ignored if zero"`
	Dir        string   `json:"dir,omitempty" jsonschema:"working directory on the instance, relative to the work dir"`
}

func (s *srv) runTest(ctx context.Context, _ *mcp.CallToolRequest, in runTestInput) (*mcp.CallToolResult, runOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, runOutput{}, err
	}
	if len(in.Packages) == 0 {
		return nil, runOutput{}, errors.New("at least one package is required")
	}
	args := []string{"test"}
	if in.Verbose {
		args = append(args, "-v")
	}
	if in.Count != 0 {
		args = append(args, "-count", strconv.Itoa(in.Count))
	}
	if in.Run != "" {
		if err := validateToken(in.Run); err != nil {
			return nil, runOutput{}, fmt.Errorf("invalid run pattern: %w", err)
		}
		args = append(args, "-run", in.Run)
	}
	for _, p := range in.Packages {
		if err := validatePathArg(p); err != nil {
			return nil, runOutput{}, fmt.Errorf("invalid package: %w", err)
		}
		args = append(args, p)
	}
	if in.Dir != "" {
		if err := validatePathArg(in.Dir); err != nil {
			return nil, runOutput{}, fmt.Errorf("invalid dir: %w", err)
		}
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	res, err := inst.Run(ctx, gomoteclient.RunOptions{Dir: in.Dir, Command: "go", Args: args})
	if err != nil && res.ExitCode < 0 {
		return nil, runOutput{}, s.fail("failed to run tests on instance", err)
	}
	out := s.formatRun(res)
	return text(runText(out), out)
}

// --- list_files ---

type listFilesInput struct {
	InstanceID string `json:"instance_id" jsonschema:"the target gomote instance identifier"`
	Dir        string `json:"dir,omitempty" jsonschema:"remote directory to list, relative to the work dir"`
	Recursive  bool   `json:"recursive,omitempty" jsonschema:"list directories recursively"`
	Digest     bool   `json:"digest,omitempty" jsonschema:"include file digests"`
}

type listFilesOutput struct {
	Entries []string `json:"entries" jsonschema:"the directory listing lines"`
}

func (s *srv) listFiles(ctx context.Context, _ *mcp.CallToolRequest, in listFilesInput) (*mcp.CallToolResult, listFilesOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, listFilesOutput{}, err
	}
	if in.Dir != "" {
		if err := validatePathArg(in.Dir); err != nil {
			return nil, listFilesOutput{}, fmt.Errorf("invalid dir: %w", err)
		}
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	entries, err := inst.Ls(ctx, gomoteclient.LsOptions{Dir: in.Dir, Recursive: in.Recursive, Digest: in.Digest})
	if err != nil {
		return nil, listFilesOutput{}, s.fail("failed to list files on instance", err)
	}
	return text(strings.Join(entries, "\n"), listFilesOutput{Entries: entries})
}

// --- remove_files ---

type removeFilesInput struct {
	InstanceID string   `json:"instance_id" jsonschema:"the target gomote instance identifier"`
	Paths      []string `json:"paths" jsonschema:"files or directories to delete; '.' clears the work directory"`
}

func (s *srv) removeFiles(ctx context.Context, _ *mcp.CallToolRequest, in removeFilesInput) (*mcp.CallToolResult, statusOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, statusOutput{}, err
	}
	if len(in.Paths) == 0 {
		return nil, statusOutput{}, errors.New("at least one path is required")
	}
	for _, p := range in.Paths {
		if err := validatePathArg(p); err != nil {
			return nil, statusOutput{}, fmt.Errorf("invalid path: %w", err)
		}
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	if err := inst.Remove(ctx, in.Paths...); err != nil {
		return nil, statusOutput{}, s.fail("failed to remove files on instance", err)
	}
	return text(fmt.Sprintf("Removed %d path(s) on %s", len(in.Paths), in.InstanceID),
		statusOutput{InstanceID: in.InstanceID, Status: "removed"})
}

// --- upload_tar ---

type uploadTarInput struct {
	InstanceID string `json:"instance_id" jsonschema:"the target gomote instance identifier"`
	LocalPath  string `json:"local_path" jsonschema:"path to a local .tar.gz, relative to the server's upload directory"`
	RemoteDir  string `json:"remote_dir,omitempty" jsonschema:"destination directory on the instance, relative to the work dir"`
}

func (s *srv) uploadTar(ctx context.Context, _ *mcp.CallToolRequest, in uploadTarInput) (*mcp.CallToolResult, statusOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, statusOutput{}, err
	}
	src, err := confinePath(s.cfg.uploadDir, in.LocalPath)
	if err != nil {
		return nil, statusOutput{}, fmt.Errorf("invalid local_path: %w", err)
	}
	if fi, statErr := os.Stat(src); statErr != nil || !fi.Mode().IsRegular() {
		return nil, statusOutput{}, errors.New("local_path does not refer to a readable file in the upload directory")
	}
	if in.RemoteDir != "" {
		if err := validatePathArg(in.RemoteDir); err != nil {
			return nil, statusOutput{}, fmt.Errorf("invalid remote_dir: %w", err)
		}
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	if err := inst.PutTar(ctx, gomoteclient.PutTarOptions{Dir: in.RemoteDir, File: src}); err != nil {
		return nil, statusOutput{}, s.fail("failed to upload archive to instance", err)
	}
	return text("Uploaded archive to "+in.InstanceID, statusOutput{InstanceID: in.InstanceID, Status: "uploaded"})
}

// --- download ---

type downloadInput struct {
	InstanceID string `json:"instance_id" jsonschema:"the target gomote instance identifier"`
	OutputPath string `json:"output_path" jsonschema:"destination .tar.gz path, relative to the server's download directory"`
	RemoteDir  string `json:"remote_dir,omitempty" jsonschema:"remote directory to archive, relative to the work dir"`
}

type downloadOutput struct {
	Path  string `json:"path" jsonschema:"the download path relative to the server's download directory"`
	Bytes int64  `json:"bytes" jsonschema:"size of the downloaded archive in bytes"`
}

func (s *srv) download(ctx context.Context, _ *mcp.CallToolRequest, in downloadInput) (*mcp.CallToolResult, downloadOutput, error) {
	inst, err := s.instanceHandle(in.InstanceID)
	if err != nil {
		return nil, downloadOutput{}, err
	}
	dest, err := confinePath(s.cfg.downloadDir, in.OutputPath)
	if err != nil {
		return nil, downloadOutput{}, fmt.Errorf("invalid output_path: %w", err)
	}
	if in.RemoteDir != "" {
		if err := validatePathArg(in.RemoteDir); err != nil {
			return nil, downloadOutput{}, fmt.Errorf("invalid remote_dir: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return nil, downloadOutput{}, s.fail("failed to prepare download directory", err)
	}
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	if err := inst.Get(ctx, gomoteclient.GetOptions{Dir: in.RemoteDir, Output: dest}); err != nil {
		return nil, downloadOutput{}, s.fail("failed to download from instance", err)
	}
	var size int64
	if fi, statErr := os.Stat(dest); statErr == nil {
		size = fi.Size()
	}
	// Report the path relative to the download root so the absolute server path
	// is not disclosed to the model.
	rel, _ := filepath.Rel(s.cfg.downloadDir, dest)
	return text(fmt.Sprintf("Downloaded %d bytes to %s", size, rel), downloadOutput{Path: rel, Bytes: size})
}

// formatRun converts a gomotecli.RunResult into the tool's runOutput, capping
// each stream so a large remote output cannot blow up the agent's context.
func (s *srv) formatRun(res gomoteclient.RunResult) runOutput {
	out := runOutput{ExitCode: res.ExitCode}
	out.Stdout, out.Truncated = capBytes(res.Stdout, s.cfg.maxOutput)
	var t2 bool
	out.Stderr, t2 = capBytes(res.Stderr, s.cfg.maxOutput)
	out.Truncated = out.Truncated || t2
	return out
}

func capBytes(b []byte, max int) (string, bool) {
	if max > 0 && len(b) > max {
		return string(b[:max]), true
	}
	return string(b), false
}

// runText renders a runOutput as readable text for clients that show content.
func runText(out runOutput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit code: %d\n", out.ExitCode)
	if out.Stdout != "" {
		fmt.Fprintf(&b, "--- stdout ---\n%s\n", out.Stdout)
	}
	if out.Stderr != "" {
		fmt.Fprintf(&b, "--- stderr ---\n%s\n", out.Stderr)
	}
	if out.Truncated {
		b.WriteString("[output truncated]\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
