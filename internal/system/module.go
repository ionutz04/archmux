// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package system serves cross-cutting endpoints: /version, /tasks,
// /events (SSE), /apply, /cluster/resources, /cluster/tasks and
// /cluster/options. Owned by WP-core. It is also the reference example of
// a module.
package system

import (
	"context"
	"sync"

	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/version"
)

type Module struct {
	server.NopModule
	deps *server.Deps

	mu           sync.Mutex
	sources      []ResourceSource
	clusterRes   ClusterResourceSource
	clusterTasks TaskSource
	applyMu      sync.Mutex
}

func NewModule() *Module { return &Module{NopModule: server.NopModule{ModName: "system"}} }

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps = d
	return nil
}

// Start reconciles the resources: section of the config file.
func (m *Module) Start(ctx context.Context) error {
	if err := m.applyConfig(ctx, m.deps.Config); err != nil {
		// A bad resource must not keep the daemon (and the API to fix it) down.
		server.Logger(m.deps).Error("config resources not applied", "err", err)
	}
	return nil
}

// Reload re-applies the resources: section (SIGHUP).
func (m *Module) Reload(ctx context.Context, cfg *config.Config) error {
	return m.applyConfig(ctx, cfg)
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
	r.Add(server.Route{
		Method: "GET", Pattern: "/events", Raw: true,
		Summary: "server-sent events, filtered by the caller's Audit privileges",
		Handler: m.events,
	})
	r.Add(server.Route{
		Method: "POST", Pattern: "/apply",
		Summary: "declarative reconcile (dry_run = plan only)",
		Handler: m.applyHandler,
	})
	r.Add(server.Route{
		Method: "GET", Pattern: "/cluster/resources",
		Summary: "resource tree rows, filtered by Audit privileges",
		Handler: m.clusterResources,
	})
	r.Add(server.Route{
		Method: "GET", Pattern: "/cluster/options",
		Perm:    server.Perm{Path: "/", Privs: []auth.Priv{auth.SysAudit}},
		Summary: "datacenter options",
		Handler: m.getOptions,
	})
	r.Add(server.Route{
		Method: "PUT", Pattern: "/cluster/options",
		Perm:    server.Perm{Path: "/", Privs: []auth.Priv{auth.SysModify}},
		Summary: "update datacenter options",
		Handler: m.setOptions,
	})
	m.taskRoutes(r)
	if m.deps != nil && m.deps.Tasks != nil {
		r.Add(server.Route{
			Method: "GET", Pattern: "/cluster/tasks",
			Summary: "recent tasks of all nodes",
			Handler: m.clusterTasksHandler,
		})
	}
}
