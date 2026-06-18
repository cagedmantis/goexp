// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gomoteclient

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
)

var (
	// builderRe matches gomote builder type names, e.g. gotip-linux-amd64 or
	// gotip-linux-amd64_c2s16-perf_vs_release.
	builderRe = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*$`)
	// instanceRe matches gomote instance names, e.g. user-gotip-linux-amd64-0.
	instanceRe = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*$`)
	// envKeyRe matches valid environment-variable keys.
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// EnvVar is a typed environment assignment passed via gomote's -e flag.
type EnvVar struct {
	Key   string
	Value string
}

// String renders the variable as KEY=VALUE.
func (e EnvVar) String() string { return e.Key + "=" + e.Value }

func (e EnvVar) validate() error {
	if !envKeyRe.MatchString(e.Key) {
		return fmt.Errorf("gomoteclient: invalid environment key %q", e.Key)
	}
	if strings.ContainsAny(e.Value, "\x00\n") {
		return fmt.Errorf("gomoteclient: environment value for %q contains an illegal character", e.Key)
	}
	return nil
}

// Instance is a handle to a single created gomote buildlet. It is safe for
// concurrent use; its methods are stateless apart from the shared Client.
type Instance struct {
	id      string
	builder string
	client  *Client
}

// ID returns the gomote instance name.
func (in *Instance) ID() string { return in.id }

// BuilderType returns the builder type the instance was created from.
func (in *Instance) BuilderType() string { return in.builder }

// InstanceInfo describes an instance reported by Client.List.
type InstanceInfo struct {
	ID  string
	Raw string // the full, unparsed line as printed by gomote list
}

// CreateOptions configures Client.Create.
type CreateOptions struct {
	// BuilderType is the gomote builder type, e.g. "gotip-linux-amd64". Required.
	BuilderType string
	// SetUpEnv are environment variables applied to the new instance via -e.
	SetUpEnv []EnvVar
	// RetrySafe permits transparent retries of Create. It is off by default
	// because a retried create can leak buildlets; enable it only when the
	// caller cleans up orphans.
	RetrySafe bool
}

// Create provisions a new buildlet and returns a handle to it. Create is not
// retried by default (see CreateOptions.RetrySafe).
func (c *Client) Create(ctx context.Context, opt CreateOptions) (*Instance, error) {
	if !builderRe.MatchString(opt.BuilderType) {
		return nil, fmt.Errorf("gomoteclient: invalid builder type %q", opt.BuilderType)
	}
	args := []string{"create"}
	for _, e := range opt.SetUpEnv {
		if err := e.validate(); err != nil {
			return nil, err
		}
		args = append(args, "-e", e.String())
	}
	args = append(args, opt.BuilderType)

	res, err := c.execRetry(ctx, opt.RetrySafe, args)
	if err != nil {
		return nil, err
	}
	id, err := parseInstanceID(res.Stdout, opt.BuilderType)
	if err != nil {
		return nil, err
	}
	in := &Instance{id: id, builder: opt.BuilderType, client: c}
	c.track(id, opt.BuilderType)
	return in, nil
}

// Instance returns a handle to an existing buildlet by ID without contacting
// the coordinator. The ID is validated for format only; operations on it fail
// if the buildlet does not actually exist.
func (c *Client) Instance(id string) (*Instance, error) {
	if !instanceRe.MatchString(id) {
		return nil, fmt.Errorf("gomoteclient: invalid instance ID %q", id)
	}
	return &Instance{id: id, client: c}, nil
}

// List returns the buildlets currently associated with the gomote credentials.
func (c *Client) List(ctx context.Context) ([]InstanceInfo, error) {
	res, err := c.execRetry(ctx, true, []string{"list"})
	if err != nil {
		return nil, err
	}
	var out []InstanceInfo
	sc := bufio.NewScanner(bytes.NewReader(res.Stdout))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		id := strings.Fields(line)[0]
		if !instanceRe.MatchString(id) {
			continue
		}
		out = append(out, InstanceInfo{ID: id, Raw: line})
	}
	return out, nil
}

// RunOptions configures Instance.Run.
type RunOptions struct {
	// Dir is the working directory on the instance (-dir).
	Dir string
	// Path sets the remote PATH (-path); elements are joined with ":". The
	// gomote tokens $PATH, $WORKDIR and $EMPTY are passed through verbatim.
	Path []string
	// Env are environment variables for the command (-e).
	Env []EnvVar
	// Command is the remote program to execute. Required.
	Command string
	// Args are the remote program's arguments. They may begin with "-".
	Args []string
}

// Run executes a command on the instance and returns its captured output. Run
// is retried only on transient infrastructure errors, never on a non-zero exit
// from the remote command itself.
func (in *Instance) Run(ctx context.Context, opt RunOptions) (RunResult, error) {
	if opt.Command == "" {
		return RunResult{}, fmt.Errorf("gomoteclient: RunOptions.Command is required")
	}
	args := []string{"run"}
	if opt.Dir != "" {
		if err := validatePositional(opt.Dir); err != nil {
			return RunResult{}, err
		}
		args = append(args, "-dir", opt.Dir)
	}
	if len(opt.Path) > 0 {
		args = append(args, "-path", strings.Join(opt.Path, ":"))
	}
	for _, e := range opt.Env {
		if err := e.validate(); err != nil {
			return RunResult{}, err
		}
		args = append(args, "-e", e.String())
	}
	args = append(args, in.id, opt.Command)
	args = append(args, opt.Args...)
	return in.client.execRetry(ctx, true, args)
}

// PutTarOptions configures Instance.PutTar.
type PutTarOptions struct {
	// Dir is the destination directory on the instance (-dir).
	Dir string
	// File is the local .tar.gz archive to upload. Required.
	File string
}

// PutTar uploads and extracts a tar archive onto the instance.
func (in *Instance) PutTar(ctx context.Context, opt PutTarOptions) error {
	if opt.File == "" {
		return fmt.Errorf("gomoteclient: PutTarOptions.File is required")
	}
	if err := validatePositional(opt.File); err != nil {
		return err
	}
	args := []string{"puttar"}
	if opt.Dir != "" {
		if err := validatePositional(opt.Dir); err != nil {
			return err
		}
		args = append(args, "-dir", opt.Dir)
	}
	args = append(args, in.id, opt.File)
	_, err := in.client.execRetry(ctx, true, args)
	return err
}

// PutOptions configures Instance.Put.
type PutOptions struct {
	// Source is the local file to upload. Required.
	Source string
	// Dest is the destination path on the instance. Optional.
	Dest string
}

// Put uploads a single file to the instance.
func (in *Instance) Put(ctx context.Context, opt PutOptions) error {
	if opt.Source == "" {
		return fmt.Errorf("gomoteclient: PutOptions.Source is required")
	}
	if err := validatePositional(opt.Source); err != nil {
		return err
	}
	args := []string{"put", in.id, opt.Source}
	if opt.Dest != "" {
		if err := validatePositional(opt.Dest); err != nil {
			return err
		}
		args = append(args, opt.Dest)
	}
	_, err := in.client.execRetry(ctx, true, args)
	return err
}

// GetOptions configures Instance.Get.
type GetOptions struct {
	// Dir is the remote directory to archive (-dir). Optional.
	Dir string
	// Output is the local path to write the downloaded .tar.gz to. Required.
	Output string
}

// Get downloads files from the instance as a tar archive (gomote gettar) and
// writes them to GetOptions.Output.
func (in *Instance) Get(ctx context.Context, opt GetOptions) error {
	if opt.Output == "" {
		return fmt.Errorf("gomoteclient: GetOptions.Output is required")
	}
	args := []string{"gettar"}
	if opt.Dir != "" {
		if err := validatePositional(opt.Dir); err != nil {
			return err
		}
		args = append(args, "-dir", opt.Dir)
	}
	args = append(args, in.id)
	res, err := in.client.execRetry(ctx, true, args)
	if err != nil {
		return err
	}
	return os.WriteFile(opt.Output, res.Stdout, 0o600)
}

// Push synchronizes the instance's Go checkout (gomote push).
func (in *Instance) Push(ctx context.Context) error {
	_, err := in.client.execRetry(ctx, true, []string{"push", in.id})
	return err
}

// Destroy tears down the instance. It is idempotent: an already-gone instance
// is treated as success.
func (in *Instance) Destroy(ctx context.Context) error {
	res, err := in.client.execRetry(ctx, true, []string{"destroy", in.id})
	if err != nil {
		if isUnknownInstance(res) {
			in.client.untrack(in.id)
			return nil
		}
		return err
	}
	in.client.untrack(in.id)
	return nil
}

// validatePositional rejects values that could be misread as flags or that
// contain control characters, guarding against argument injection.
func validatePositional(s string) error {
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("gomoteclient: argument %q must not begin with '-'", s)
	}
	if strings.ContainsAny(s, "\x00\n") {
		return fmt.Errorf("gomoteclient: argument %q contains an illegal character", s)
	}
	return nil
}

// parseInstanceID extracts the created instance name from gomote create output.
// It returns the last line that both validates as an instance name and contains
// the builder type, tolerating interleaved status output.
func parseInstanceID(out []byte, builder string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	var found string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !instanceRe.MatchString(line) || !strings.Contains(line, builder) {
			continue
		}
		found = line
	}
	if found == "" {
		return "", fmt.Errorf("gomoteclient: could not parse instance ID from create output")
	}
	return found, nil
}

// isUnknownInstance reports whether stderr indicates the instance no longer
// exists, which Destroy treats as success.
func isUnknownInstance(res RunResult) bool {
	s := strings.ToLower(string(res.Stderr))
	return strings.Contains(s, "no such") ||
		strings.Contains(s, "unknown") ||
		strings.Contains(s, "not found") ||
		strings.Contains(s, "expired")
}
