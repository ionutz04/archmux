// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package ct is the LXC layer: API handlers for /nodes/{node}/lxc/...,
// lxc config generation, lifecycle via lxc-* tools, templates, rootfs and
// mount points on archmox storages, console/exec. Owned by WP-ct.
package ct

import (
	"archmox.dev/archmox/internal/cluster"
	"archmox.dev/archmox/internal/container"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
)

type Module struct {
	server.NopModule
	Storage storage.Manager
	Network network.Resolver
	Cluster cluster.Service
	driver  container.Driver
}

func NewModule(st storage.Manager, nw network.Resolver, cl cluster.Service) *Module {
	return &Module{NopModule: server.NopModule{ModName: "ct"}, Storage: st, Network: nw, Cluster: cl}
}

func (m *Module) Driver() container.Driver { return m.driver }
