// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Resource URIs exposed by the server. They give an agent a cheap, cacheable way
// to read current state without a tool call round-trip in its reasoning.
const (
	uriInstances = "gomote://instances"
	uriBuilders  = "gomote://builders"
)

// registerResources wires the read-only state resources onto the server.
func (s *srv) registerResources(server *mcp.Server) {
	server.AddResource(&mcp.Resource{
		Name:        "active-instances",
		URI:         uriInstances,
		Title:       "Active gomote instances",
		Description: "JSON array of the gomote instances currently alive under the configured credentials.",
		MIMEType:    "application/json",
	}, s.readInstances)

	server.AddResource(&mcp.Resource{
		Name:        "builder-types",
		URI:         uriBuilders,
		Title:       "Available builder types",
		Description: "JSON array of builder types (target GOOS/GOARCH + toolchain) the coordinator currently offers.",
		MIMEType:    "application/json",
	}, s.readBuilders)
}

func (s *srv) readInstances(ctx context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	insts, err := s.client.List(ctx)
	if err != nil {
		return nil, s.fail("failed to list instances", err)
	}
	views := make([]instanceView, 0, len(insts))
	for _, in := range insts {
		views = append(views, instanceView{ID: in.ID, Raw: in.Raw})
	}
	return jsonResource(uriInstances, views)
}

func (s *srv) readBuilders(ctx context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	ctx, cancel := s.callCtx(ctx)
	defer cancel()
	bts, err := s.client.BuilderTypes(ctx)
	if err != nil {
		return nil, s.fail("failed to list builder types", err)
	}
	names := make([]string, 0, len(bts))
	for _, b := range bts {
		if len(s.cfg.allowedBuilders) == 0 || slices.Contains(s.cfg.allowedBuilders, b.String()) {
			names = append(names, b.String())
		}
	}
	return jsonResource(uriBuilders, names)
}

// jsonResource marshals v and wraps it as a single application/json resource.
func jsonResource(uri string, v any) (*mcp.ReadResourceResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     string(b),
		}},
	}, nil
}
