// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package backup: vzdump-like backups of VMs/CTs, scheduled jobs,
// retention, restore. Serves /nodes/{node}/vzdump, /cluster/backup,
// /nodes/{node}/qemu/{vmid}/restore. Owned by WP-backup (milestone M7).
package backup

import (
	"archmox.dev/archmox/internal/container"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
)

type Module struct {
	server.NopModule
	VM      hypervisor.Driver
	CT      container.Driver
	Storage storage.Manager
}

func NewModule(vm hypervisor.Driver, ct container.Driver, st storage.Manager) *Module {
	return &Module{NopModule: server.NopModule{ModName: "backup"}, VM: vm, CT: ct, Storage: st}
}
