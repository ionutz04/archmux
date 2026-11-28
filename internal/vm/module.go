// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package vm is the QEMU/KVM layer: API handlers for /nodes/{node}/qemu/...,
// libvirt XML generation/merge, lifecycle, hotplug/pending changes,
// snapshots, clones, cloud-init, VNC/serial console proxying.
// Owned by WP-vm. Talks to libvirt with github.com/digitalocean/go-libvirt
// over /run/libvirt/libvirt-sock (monolithic libvirtd on omarchyhq) or
// virtqemud-sock (modular daemons); QMP side channel in internal/qmp.
//
// Store documents (docs/ARCHITECTURE.md §13): /guests/qemu/<vmid>/config
// is the desired state and the source of truth; /basexml is the persistent
// libvirt definition as archmox last wrote (or adopted) it and the base
// of every merge; /pending records the values the running guest still
// uses for keys changed since its start (see store.go).
package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/cluster"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
)

// Event types published on the bus.
const (
	EventGuestStatus = "guest.status"
	EventGuestConfig = "guest.config"
)

type Module struct {
	server.NopModule
	Storage storage.Manager
	Network network.Resolver
	Cluster cluster.Service
	driver  *driver
	access  *qemuAccess

	deps    *server.Deps
	log     *slog.Logger
	lv      *conn
	tickets *ticketStore

	cancel context.CancelFunc
	wg     sync.WaitGroup

	// cpu usage samples for status/current
	cpuMu      sync.Mutex
	cpuSamples map[api.VMID]cpuSample
}

type cpuSample struct {
	cpuTime uint64
	at      time.Time
	vcpus   int
}

func NewModule(st storage.Manager, nw network.Resolver, cl cluster.Service) *Module {
	m := &Module{NopModule: server.NopModule{ModName: "vm"}, Storage: st, Network: nw, Cluster: cl, cpuSamples: map[api.VMID]cpuSample{}}
	m.driver = &driver{m: m}
	m.access = newQEMUAccess()
	return m
}

// Driver exposes the hypervisor consumer contract. It is usable from
// construction on; operations fail with "unavailable" until Init ran.
func (m *Module) Driver() hypervisor.Driver { return m.driver }

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps = d
	m.log = server.Logger(d).With("module", "vm")
	m.lv = newConn(d.Config.Libvirt.Socket, d.Config.Libvirt.URI, m.log)
	m.tickets = newTicketStore()
	if m.Storage == nil {
		m.log.Warn("storage manager not available: disk allocation, clones and cloud-init need it; path: volumes still work")
	}
	if m.Network == nil {
		m.log.Warn("network resolver not available: NIC networks are treated as libvirt network names")
	}
	if m.Cluster == nil {
		m.log.Warn("cluster service not available: VMIDs are reserved directly in the store")
	}
	if d.Apply != nil {
		d.Apply.Register(&reconciler{m: m})
	}
	return nil
}

func (m *Module) Start(ctx context.Context) error {
	ctx, m.cancel = context.WithCancel(ctx)
	m.wg.Add(1)
	go m.eventLoop(ctx)
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	if m.cancel != nil {
		m.cancel()
	}
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	if m.lv != nil {
		m.lv.close()
	}
	return nil
}

// ---------------------------------------------------------------- routes

func (m *Module) Routes(r server.Router) {
	vm := func(privs ...auth.Priv) server.Perm { return server.Perm{Path: "/vms/{vmid}", Privs: privs} }
	add := func(method, pattern string, perm server.Perm, raw bool, summary string, h server.Handler) {
		r.Add(server.Route{Method: method, Pattern: pattern, Perm: perm, NodeLocal: true, Raw: raw, Summary: summary, Handler: h})
	}
	add("GET", "/nodes/{node}/qemu", server.Perm{}, false, "list VMs of the node", m.hList)
	add("POST", "/nodes/{node}/qemu", server.Perm{Path: "/vms", Privs: []auth.Priv{auth.VMAllocate}}, false, "create a VM (task qmcreate)", m.hCreate)
	add("DELETE", "/nodes/{node}/qemu/{vmid}", vm(auth.VMAllocate), false, "delete a VM and its disks (task qmdestroy)", m.hDelete)
	add("GET", "/nodes/{node}/qemu/{vmid}/config", vm(auth.VMAudit), false, "VM config (?current=true hides pending values)", m.hGetConfig)
	add("PUT", "/nodes/{node}/qemu/{vmid}/config", vm(auth.VMConfigOptions), false, "partial config update; hot-pluggable changes apply live, others become pending", m.hPutConfig)
	add("GET", "/nodes/{node}/qemu/{vmid}/pending", vm(auth.VMAudit), false, "config keys waiting for a restart", m.hPending)
	add("GET", "/nodes/{node}/qemu/{vmid}/status/current", vm(auth.VMAudit), false, "runtime status", m.hStatus)
	add("POST", "/nodes/{node}/qemu/{vmid}/status/{action}", vm(auth.VMPowerMgmt), false, "start|stop|shutdown|reboot|reset|suspend|resume (task)", m.hPower)
	add("POST", "/nodes/{node}/qemu/{vmid}/resize", vm(auth.VMConfigDisk), false, "grow a disk (task qmresize)", m.hResize)
	add("POST", "/nodes/{node}/qemu/{vmid}/move_disk", vm(auth.VMConfigDisk), false, "move a disk to another storage (task qmmove)", m.hMoveDisk)
	add("POST", "/nodes/{node}/qemu/{vmid}/clone", vm(auth.VMClone), false, "clone (task qmclone)", m.hClone)
	add("POST", "/nodes/{node}/qemu/{vmid}/template", vm(auth.VMAllocate), false, "convert to a template (task qmtemplate)", m.hTemplate)
	add("GET", "/nodes/{node}/qemu/{vmid}/snapshot", vm(auth.VMAudit), false, "list snapshots", m.hSnapList)
	add("POST", "/nodes/{node}/qemu/{vmid}/snapshot", vm(auth.VMSnapshot), false, "create a snapshot (task qmsnapshot)", m.hSnapCreate)
	add("GET", "/nodes/{node}/qemu/{vmid}/snapshot/{snapname}", vm(auth.VMAudit), false, "snapshot details", m.hSnapGet)
	add("DELETE", "/nodes/{node}/qemu/{vmid}/snapshot/{snapname}", vm(auth.VMSnapshot), false, "delete a snapshot (task qmdelsnapshot)", m.hSnapDelete)
	add("POST", "/nodes/{node}/qemu/{vmid}/snapshot/{snapname}/rollback", vm(auth.VMSnapshotRollback), false, "roll back to a snapshot (task qmrollback)", m.hSnapRollback)
	add("POST", "/nodes/{node}/qemu/{vmid}/vncproxy", vm(auth.VMConsole), false, "one-time VNC console ticket", m.hVNCProxy)
	add("GET", "/nodes/{node}/qemu/{vmid}/vncwebsocket", server.Perm{}, true, "VNC WebSocket (binary subprotocol, raw RFB)", m.hVNCWebSocket)
	add("POST", "/nodes/{node}/qemu/{vmid}/termproxy", vm(auth.VMConsole), false, "one-time serial console ticket", m.hTermProxy)
	add("GET", "/nodes/{node}/qemu/{vmid}/termproxy/ws", server.Perm{}, true, "serial console WebSocket (xterm.js/termproxy protocol)", m.hTermWebSocket)
	add("POST", "/nodes/{node}/qemu/{vmid}/agent/{command}", server.Perm{Path: "/vms/{vmid}", Privs: []auth.Priv{auth.VMGuestAgent, auth.VMAudit}, Any: true}, false, "guest agent command", m.hAgent)
	add("PUT", "/nodes/{node}/qemu/{vmid}/cloudinit", vm(auth.VMConfigCloudinit), false, "regenerate the cloud-init ISO (task qmcloudinit)", m.hCloudInitRegen)
	add("GET", "/nodes/{node}/qemu/{vmid}/cloudinit/dump", vm(auth.VMAudit), true, "generated cloud-init data (?type=user|network|meta)", m.hCloudInitDump)
	add("POST", "/nodes/{node}/qemu/{vmid}/unlock", server.Perm{RootOnly: true}, false, "clear a stale lock", m.hUnlock)
	add("POST", "/nodes/{node}/qemu/{vmid}/monitor", server.Perm{RootOnly: true}, false, "read-only QMP/HMP query (docs/ARCHITECTURE.md §5.3)", m.hMonitor)
}

// ---------------------------------------------------------------- helpers

func (m *Module) env() *renderEnv {
	e := &renderEnv{Node: m.deps.Node}
	if m.Cluster != nil {
		e.Cluster = m.Cluster.LocalID()
	}
	if m.Storage != nil {
		e.DiskSource = func(volid string) (string, string, bool, error) {
			p, f, err := m.Storage.Path(context.Background(), volid)
			if err != nil {
				return "", "", false, err
			}
			return p, f, strings.HasPrefix(p, "/dev/"), nil
		}
	}
	if m.Network != nil {
		e.NIC = func(id string) (network.Attachment, error) {
			return m.Network.Resolve(context.Background(), id)
		}
	}
	e.SerialSocket = func(cfg *api.VMConfig, serial string) string { return "" }
	return e
}

// vmFromRequest loads the config of the {vmid} in the path.
func (m *Module) vmFromRequest(r *server.Request) (*api.VMConfig, uint64, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, 0, err
	}
	return m.loadConfig(r.Context(), vmid)
}

func (m *Module) domainState(ctx context.Context, cfg *api.VMConfig) (libvirt.DomainState, error) {
	st, err := m.lv.state(ctx, cfg.Libvirt.DomainName)
	if err != nil && api.IsCode(err, api.CodeNotFound) {
		return libvirt.DomainShutoff, nil
	}
	return st, err
}

// backupXML writes the previous inactive XML of a guest before a redefine
// (docs/ARCHITECTURE.md §5.2) and keeps the newest 20.
func (m *Module) backupXML(vmid api.VMID, xml string) {
	dir := filepath.Join(m.deps.Config.Libvirt.BackupDir, vmid.String())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		m.log.Warn("xml backup dir", "err", err)
		return
	}
	name := filepath.Join(dir, time.Now().UTC().Format("20060102T150405.000000Z")+".xml")
	if err := os.WriteFile(name, []byte(xml), 0o600); err != nil {
		m.log.Warn("xml backup", "err", err)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".xml") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > 20 {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}

// define renders merge(base, cfg) and defines it if it differs from the
// current persistent definition. It refreshes the stored base XML and
// returns whether libvirt was called.
func (m *Module) define(ctx context.Context, cfg *api.VMConfig) (bool, error) {
	l, err := m.lv.get(ctx)
	if err != nil {
		return false, err
	}
	name := cfg.Libvirt.DomainName
	var base *Node
	current, curErr := m.lv.xmlInactive(ctx, name)
	if curErr == nil {
		if stored, err := m.loadBase(ctx, cfg.VMID); err == nil && stored != "" {
			base, err = ParseXML(stored)
			if err != nil {
				return false, fmt.Errorf("stored base XML of VM %d: %w", cfg.VMID, err)
			}
			// If the definition changed behind our back (virsh edit), the
			// current definition is the better base: it keeps those edits.
			if cur, err := ParseXML(current); err == nil && cur.Canonical() != base.Canonical() {
				m.log.Info("libvirt definition changed outside archmox; using it as merge base", "vm", cfg.VMID)
				base = cur
			}
		} else {
			base, err = ParseXML(current)
			if err != nil {
				return false, err
			}
		}
	} else if !api.IsCode(curErr, api.CodeNotFound) {
		return false, curErr
	}
	var out *Node
	if base == nil {
		out, err = Render(cfg, m.env())
	} else {
		out, err = Merge(base, cfg, m.env())
	}
	if err != nil {
		return false, err
	}
	if base != nil && out.Canonical() == base.Canonical() {
		return false, nil
	}
	if curErr == nil {
		m.backupXML(cfg.VMID, current)
	}
	if _, err := l.DomainDefineXMLFlags(out.String(), libvirt.DomainDefineValidate); err != nil {
		return false, lvErr(err)
	}
	fresh, err := m.lv.xmlInactive(ctx, name)
	if err != nil {
		return true, err
	}
	if err := m.saveBase(ctx, cfg.VMID, fresh); err != nil {
		return true, err
	}
	return true, nil
}

func (m *Module) publish(typ string, vmid api.VMID, data any) {
	if m.deps == nil || m.deps.Events == nil {
		return
	}
	var raw json.RawMessage
	if data != nil {
		raw, _ = json.Marshal(data)
	}
	m.deps.Events.Publish(api.Event{Type: typ, Node: m.deps.Node, ID: "qemu/" + vmid.String(), Data: raw})
}

// ---------------------------------------------------------------- event loop

// eventLoop relays libvirt lifecycle events to the bus and clears pending
// changes when a guest cold-starts. It reconnects with backoff.
func (m *Module) eventLoop(ctx context.Context) {
	defer m.wg.Done()
	backoff := time.Second
	for ctx.Err() == nil {
		l, err := m.lv.get(ctx)
		if err != nil {
			m.log.Debug("event loop: libvirt not reachable", "err", err)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		events, err := l.LifecycleEvents(ctx)
		if err != nil {
			m.log.Warn("event loop: subscribe", "err", err)
			if !sleepCtx(ctx, backoff) {
				return
			}
			continue
		}
		m.log.Info("libvirt lifecycle events subscribed")
	recv:
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-events:
				if !ok {
					break recv
				}
				m.handleLifecycle(ctx, ev)
			case <-l.Disconnected():
				break recv
			}
		}
		m.log.Warn("libvirt event stream ended; reconnecting")
		if !sleepCtx(ctx, backoff) {
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (m *Module) handleLifecycle(ctx context.Context, ev libvirt.DomainEventLifecycleMsg) {
	vmid, ok := m.vmidByDomain(ctx, ev.Dom.Name)
	if !ok {
		return
	}
	var status api.GuestStatus
	switch libvirt.DomainEventType(ev.Event) {
	case libvirt.DomainEventStarted, libvirt.DomainEventResumed:
		status = api.StatusRunning
	case libvirt.DomainEventSuspended, libvirt.DomainEventPmsuspended:
		status = api.StatusPaused
	case libvirt.DomainEventStopped, libvirt.DomainEventShutdown, libvirt.DomainEventCrashed:
		status = api.StatusStopped
	case libvirt.DomainEventUndefined:
		status = api.StatusUnknown
	default:
		return
	}
	if libvirt.DomainEventType(ev.Event) == libvirt.DomainEventStarted {
		if err := m.savePending(ctx, vmid, nil); err != nil {
			m.log.Warn("clear pending", "vm", vmid, "err", err)
		}
	}
	m.publish(EventGuestStatus, vmid, map[string]any{"vmid": vmid, "status": status, "domain": ev.Dom.Name})
}
