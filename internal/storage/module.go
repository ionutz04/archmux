// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import "archmox.dev/archmox/internal/server"

// Module serves /storage and /nodes/{node}/storage/... and implements Manager.
type Module struct {
	server.NopModule
	mgr Manager
}

func NewModule() *Module { return &Module{NopModule: server.NopModule{ModName: "storage"}} }

// Manager returns the volume manager (nil until implemented).
func (m *Module) Manager() Manager { return m.mgr }
