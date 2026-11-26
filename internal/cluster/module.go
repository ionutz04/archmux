// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import "archmox.dev/archmox/internal/server"

// Module serves /cluster/... (members, discovery, pending, invitations) and
// runs discovery and the peer listener on the cluster port.
type Module struct {
	server.NopModule
	svc Service
}

func NewModule() *Module { return &Module{NopModule: server.NopModule{ModName: "cluster"}} }

// Service returns the cluster service (nil until implemented).
func (m *Module) Service() Service { return m.svc }
