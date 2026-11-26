// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import "archmox.dev/archmox/internal/server"

// Module serves /nodes/{node}/network/... and implements Resolver.
type Module struct {
	server.NopModule
	res Resolver
}

func NewModule() *Module { return &Module{NopModule: server.NopModule{ModName: "network"}} }

// Resolver returns the network resolver (nil until implemented).
func (m *Module) Resolver() Resolver { return m.res }
