// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package adopt takes over existing libvirt domains and networks in place
// (no disk copy, no restart): XML backup, model import, metadata tagging,
// storage/network mapping. Serves /nodes/{node}/adopt/... Owned by WP-migrate.
package adopt

import (
	"archmox.dev/archmox/internal/cluster"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
)

type Module struct {
	server.NopModule
	VM      hypervisor.Driver
	Storage storage.Manager
	Network network.Resolver
	Cluster cluster.Service
}

func NewModule(vm hypervisor.Driver, st storage.Manager, nw network.Resolver, cl cluster.Service) *Module {
	return &Module{NopModule: server.NopModule{ModName: "adopt"}, VM: vm, Storage: st, Network: nw, Cluster: cl}
}
