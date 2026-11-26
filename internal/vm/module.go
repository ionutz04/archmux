// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package vm is the QEMU/KVM layer: API handlers for /nodes/{node}/qemu/...,
// libvirt XML generation/merge, lifecycle, hotplug/pending changes,
// snapshots, clones, cloud-init, VNC/serial console proxying.
// Owned by WP-vm. Talks to libvirt with github.com/digitalocean/go-libvirt
// over /run/libvirt/libvirt-sock (monolithic libvirtd on omarchyhq) or
// virtqemud-sock (modular daemons); QMP side channel in internal/qmp.
package vm

import (
	"archmox.dev/archmox/internal/cluster"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
)

type Module struct {
	server.NopModule
	Storage storage.Manager
	Network network.Resolver
	Cluster cluster.Service
	driver  hypervisor.Driver
}

func NewModule(st storage.Manager, nw network.Resolver, cl cluster.Service) *Module {
	return &Module{NopModule: server.NopModule{ModName: "vm"}, Storage: st, Network: nw, Cluster: cl}
}

// Driver exposes the hypervisor consumer contract (nil until implemented).
func (m *Module) Driver() hypervisor.Driver { return m.driver }
