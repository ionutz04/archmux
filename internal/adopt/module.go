// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package adopt takes over existing libvirt domains and networks in place
// (no disk copy, no restart): XML backup, model import, metadata tagging,
// storage/network mapping. Serves /nodes/{node}/adopt/... Owned by WP-migrate.
//
// The only libvirt write of an adoption is the archmox <metadata> element
// (virDomainSetMetadata, persistent and live); release removes it again, so
// adopt followed by release leaves the domain XML byte-identical. Full
// rollback is `virsh define <backup>/domain-<name>.inactive.xml`
// (docs/ADOPT-RUN.md).
package adopt

import (
	"context"
	"log/slog"
	"os/exec"
	"path/filepath"
	"sync"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/cluster"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// guestRegistry is the additive part of WP-vm's driver that adoption uses
// (docs/WORKPLAN.md §5): store or delete the archmox documents of a domain
// without any libvirt call.
type guestRegistry interface {
	Register(ctx context.Context, cfg *api.VMConfig, baseXML string) error
	Forget(ctx context.Context, vmid api.VMID) error
	Config(ctx context.Context, vmid api.VMID) (*api.VMConfig, error)
}

// networkRegistry is WP-net's inverse of RegisterLibvirt.
type networkRegistry interface {
	UnregisterLibvirt(ctx context.Context, name string) error
}

// storageDeleter removes a storage definition (never data); release uses it
// for storages that the adoption created.
type storageDeleter interface {
	Delete(ctx context.Context, id, digest string) error
}

// Runner runs a read-only host command (host checks, root-only backup
// extras). Tests replace it.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

type Module struct {
	server.NopModule
	VM      hypervisor.Driver
	Storage storage.Manager
	Network network.Resolver
	Cluster cluster.Service

	// Optional overrides (tests); Init fills the defaults.
	Host      Host
	Run       Runner
	BackupDir string
	// Root reports whether root-only reads (nft, ufw) are attempted for the
	// backup record. Default: euid == 0.
	Root func() bool
	// Files maps host files read by checks/backups to test copies.
	Files map[string]string

	deps *server.Deps
	node string
	log  *slog.Logger
	mu   sync.Mutex // serialises adopt/release workers
}

func NewModule(vm hypervisor.Driver, st storage.Manager, nw network.Resolver, cl cluster.Service) *Module {
	return &Module{NopModule: server.NopModule{ModName: "adopt"}, VM: vm, Storage: st, Network: nw, Cluster: cl}
}

func (m *Module) Init(ctx context.Context, d *server.Deps) error {
	m.deps = d
	m.node = d.Node
	m.log = d.Log
	if m.log == nil {
		m.log = slog.Default()
	}
	if m.Run == nil {
		m.Run = execRunner
	}
	if m.Root == nil {
		m.Root = isRoot
	}
	if d.Config != nil {
		if m.Host == nil {
			m.Host = NewHost(d.Config.Libvirt.Socket)
		}
		if m.BackupDir == "" {
			m.BackupDir = d.Config.Libvirt.BackupDir
			if m.BackupDir == "" {
				m.BackupDir = filepath.Join(d.Config.Paths.StateDir, "backup", "libvirt-xml")
			}
		}
	}
	if m.Host == nil {
		m.Host = NewHost("")
	}
	return nil
}

func (m *Module) Routes(r server.Router) {
	node := func(p ...auth.Priv) server.Perm { return server.Perm{Path: "/nodes/{node}", Privs: p} }
	add := func(method, pattern, summary string, perm server.Perm, h server.Handler) {
		r.Add(server.Route{Method: method, Pattern: pattern, Perm: perm, Handler: h, Summary: summary, NodeLocal: true})
	}
	add("GET", "/nodes/{node}/adopt/scan", "read-only preflight of libvirt objects and host checks", node(auth.SysAudit), m.hScan)
	add("POST", "/nodes/{node}/adopt", "adopt a libvirt domain or network in place (dry_run: plan)", node(auth.SysModify), m.hAdopt)
	add("POST", "/nodes/{node}/adopt/release", "forget an adopted guest or network", node(auth.SysModify), m.hRelease)
	add("GET", "/nodes/{node}/adopt/backups", "adoption XML backups", node(auth.SysAudit), m.hBackups)
}

func (m *Module) ready() error {
	if m.deps == nil {
		return api.Unavailable("adopt module not initialised")
	}
	if m.VM == nil {
		return api.Unavailable("adoption needs the vm module")
	}
	return nil
}

func (m *Module) registry() (guestRegistry, error) {
	g, ok := m.VM.(guestRegistry)
	if !ok {
		return nil, api.NotSupported("the vm driver cannot register adopted guests")
	}
	return g, nil
}

func (m *Module) st() store.Store { return m.deps.Store }

func (m *Module) tm() tasks.Manager { return m.deps.Tasks }

func (m *Module) checkNode(r *server.Request) error {
	if n := r.PathValue("node"); n != "" && n != m.node {
		return api.NotFound("node %s not found", n)
	}
	return nil
}

func (m *Module) publish(typ, id string) {
	if m.deps == nil || m.deps.Events == nil {
		return
	}
	m.deps.Events.Publish(api.Event{Type: typ, Node: m.node, ID: id})
}
