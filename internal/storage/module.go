// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"time"

	"archmox.dev/archmox/internal/server"
)

// Module serves /storage and /nodes/{node}/storage/... and implements Manager.
type Module struct {
	server.NopModule
	mgr  *LocalManager
	deps *server.Deps
	// unitDir holds persistent mount unit files created by disks/directory.
	unitDir string
	// allowLoop lets disk operations target loop devices (tests only).
	allowLoop bool
	cancel    context.CancelFunc
}

func NewModule() *Module {
	return &Module{NopModule: server.NopModule{ModName: "storage"}, mgr: NewManager()}
}

// Manager returns the volume manager. It is usable after Init.
func (m *Module) Manager() Manager { return m.mgr }

// Local returns the concrete manager (status helpers for the stats collector).
func (m *Module) Local() *LocalManager { return m.mgr }

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps = d
	m.mgr.Bind(d.Store, d.Node, d.Events, server.Logger(d))
	if d.Config != nil {
		m.unitDir = d.Config.StateFile("units")
	}
	if d.Apply != nil {
		d.Apply.Register(&reconciler{m: m.mgr, node: d.Node})
	}
	return nil
}

// Start seeds the default "local" storage on first start (later starts
// migrate its default content list) and activates all storages of this
// node in the background (NFS mount units).
func (m *Module) Start(ctx context.Context) error {
	if m.deps == nil || m.deps.Store == nil {
		return nil
	}
	bctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	log := server.Logger(m.deps)
	go func() {
		sctx, scancel := context.WithTimeout(bctx, 30*time.Second)
		defer scancel()
		if m.deps.Config != nil {
			if err := m.mgr.SeedDefaults(sctx, m.deps.Config.StateFile("storage", "local")); err != nil {
				log.Warn("seeding default storage", "err", err)
			}
		}
		m.mgr.ActivateAll(bctx)
	}()
	return nil
}

func (m *Module) Stop(context.Context) error {
	if m.cancel != nil {
		m.cancel()
	}
	return nil
}
