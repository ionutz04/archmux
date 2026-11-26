// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package system serves cross-cutting endpoints: /version, /tasks
// aggregation, /events (SSE), /apply, /cluster/resources. Owned by WP-core.
// It is also the reference example of a module.
package system

import (
	"context"

	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/version"
)

type Module struct {
	server.NopModule
	deps *server.Deps
}

func NewModule() *Module { return &Module{NopModule: server.NopModule{ModName: "system"}} }

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps = d
	return nil
}

// VersionInfo is the body of GET /version.
type VersionInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	API     string `json:"api"`
	Node    string `json:"node"`
}

func (m *Module) Routes(r server.Router) {
	r.Add(server.Route{
		Method:  "GET",
		Pattern: "/version",
		Summary: "archmox version of the answering node",
		Handler: func(req *server.Request) (any, error) {
			return VersionInfo{Version: version.Version, Commit: version.Commit, API: version.APIVersion, Node: req.Node}, nil
		},
	})
	m.taskRoutes(r)
}
