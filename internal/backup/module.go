// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package backup: vzdump-like backups of VMs/CTs, scheduled jobs,
// retention, restore and the notification target. Serves
// /nodes/{node}/vzdump, /nodes/{node}/restore, /cluster/backup,
// /nodes/{node}/storage/{storage}/prunebackups and /cluster/notifications.
// Owned by WP-backup (milestone M7).
//
// Backups: VMs through libvirt's push-mode backup job (virDomainBackupBegin;
// live, point-in-time, no downtime) or qemu-img for stopped VMs; CTs as
// tarballs of their volumes while frozen or stopped. Archive format: see
// archive.go. Scheduling: an internal scheduler (scheduler.go) evaluates
// the jobs' systemd calendar specs; see its comment for why not timers.
package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/container"
	"archmox.dev/archmox/internal/ct"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// vmBackup is what the backup module needs from the VM driver beyond
// hypervisor.Driver (additive methods of internal/vm).
type vmBackup interface {
	Config(ctx context.Context, vmid api.VMID) (*api.VMConfig, error)
	BackupPush(ctx context.Context, vmid api.VMID, targets map[string]string, afterStart func(), log tasks.Logger) error
	TPMStateDir(cfg *api.VMConfig) string
	Restore(ctx context.Context, cfg *api.VMConfig, fill func(ctx context.Context, cfg *api.VMConfig) error, log tasks.Logger) error
	Destroy(ctx context.Context, vmid api.VMID, log tasks.Logger) error
}

// ctBackup is the same for the container driver (internal/ct).
type ctBackup interface {
	Config(ctx context.Context, vmid api.VMID) (api.CTConfig, error)
	ArchiveVolumes(ctx context.Context, vmid api.VMID, dir string, log tasks.Logger) ([]ct.VolumeTar, error)
	Restore(ctx context.Context, spec api.CTConfig, tars map[string]string, log tasks.Logger) error
	Destroy(ctx context.Context, vmid api.VMID, log tasks.Logger) error
}

// contentLister is the part of *storage.LocalManager prune and notes use.
type contentLister interface {
	ListContent(ctx context.Context, storage string, content api.ContentType, vmid api.VMID) ([]api.Volume, error)
	SetVolumeAttrs(ctx context.Context, volid string, notes *string, protected *bool) (bool, error)
}

type Module struct {
	server.NopModule
	VM      hypervisor.Driver
	CT      container.Driver
	Storage storage.Manager

	vmd   vmBackup
	ctd   ctBackup
	cl    contentLister
	deps  *server.Deps
	log   *slog.Logger
	node  string
	sched *scheduler
	ntf   *notifier

	// Now is the clock (tests).
	Now func() time.Time
	// NoLoop disables the scheduler and notifier goroutines (tests).
	NoLoop bool

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewModule(vm hypervisor.Driver, ct container.Driver, st storage.Manager) *Module {
	m := &Module{NopModule: server.NopModule{ModName: "backup"}, VM: vm, CT: ct, Storage: st, Now: time.Now}
	m.vmd, _ = vm.(vmBackup)
	m.ctd, _ = ct.(ctBackup)
	m.cl, _ = st.(contentLister)
	return m
}

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps = d
	m.log = server.Logger(d).With("module", "backup")
	m.node = d.Node
	if m.Storage == nil {
		m.log.Warn("storage manager missing: backup and restore disabled")
	}
	m.sched = newScheduler(m)
	m.ntf = newNotifier(m)
	if d.Apply != nil {
		d.Apply.Register(&jobReconciler{m: m})
	}
	return nil
}

func (m *Module) Start(context.Context) error {
	if m.NoLoop {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.wg.Add(2)
	go func() { defer m.wg.Done(); m.sched.run(ctx) }()
	go func() { defer m.wg.Done(); m.ntf.run(ctx) }()
	return nil
}

func (m *Module) Stop(context.Context) error {
	if m.cancel != nil {
		m.cancel()
		m.wg.Wait()
	}
	return nil
}

func (m *Module) Routes(r server.Router) {
	audit := server.Perm{Path: "/", Privs: []auth.Priv{auth.SysAudit}}
	modify := server.Perm{Path: "/", Privs: []auth.Priv{auth.SysModify}}
	// vzdump/restore check VM.Backup / VM.Allocate per guest and the
	// datastore privileges in the handler; any principal may call them.
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/vzdump", NodeLocal: true, Summary: "back up guests now", Handler: m.hVzdump})
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/restore", NodeLocal: true, Summary: "restore a backup archive", Handler: m.hRestore})
	r.Add(server.Route{Method: "POST", Pattern: "/nodes/{node}/storage/{storage}/prunebackups", NodeLocal: true,
		Perm: server.Perm{Path: "/storage/{storage}", Privs: []auth.Priv{auth.DatastoreAllocate}}, Summary: "prune backups (dry run lists marks)", Handler: m.hPrune})
	r.Add(server.Route{Method: "GET", Pattern: "/cluster/backup", Perm: audit, Summary: "backup jobs", Handler: m.hListJobs})
	r.Add(server.Route{Method: "POST", Pattern: "/cluster/backup", Perm: modify, Summary: "create a backup job", Handler: m.hCreateJob})
	r.Add(server.Route{Method: "GET", Pattern: "/cluster/backup/{id}", Perm: audit, Summary: "one backup job", Handler: m.hGetJob})
	r.Add(server.Route{Method: "PUT", Pattern: "/cluster/backup/{id}", Perm: modify, Summary: "update a backup job", Handler: m.hUpdateJob})
	r.Add(server.Route{Method: "DELETE", Pattern: "/cluster/backup/{id}", Perm: modify, Summary: "delete a backup job", Handler: m.hDeleteJob})
	r.Add(server.Route{Method: "POST", Pattern: "/cluster/backup/{id}/run", Perm: modify, Summary: "run a backup job now", Handler: m.hRunJob})
	r.Add(server.Route{Method: "GET", Pattern: "/cluster/notifications", Perm: audit, Summary: "notification target", Handler: m.hGetNotify})
	r.Add(server.Route{Method: "PUT", Pattern: "/cluster/notifications", Perm: modify, Summary: "set the notification target", Handler: m.hSetNotify})
	r.Add(server.Route{Method: "POST", Pattern: "/cluster/notifications/test", Perm: modify, Summary: "send a test notification", Handler: m.hTestNotify})
}

func (m *Module) ready() error {
	if m.deps == nil {
		return api.Unavailable("backup module not initialised")
	}
	if m.Storage == nil {
		return api.Unavailable("storage manager not available")
	}
	return nil
}

// ---------------------------------------------------------------- guests

// guestRef is a guest found in the store.
type guestRef struct {
	Type api.GuestType
	VMID api.VMID
	Node string
	Name string
}

// lookupGuest finds a VM or CT config by VMID.
func (m *Module) lookupGuest(ctx context.Context, vmid api.VMID) (guestRef, bool) {
	for _, t := range []api.GuestType{api.GuestQEMU, api.GuestLXC} {
		key := store.KeyVM(int(vmid))
		if t == api.GuestLXC {
			key = store.KeyCT(int(vmid))
		}
		e, err := m.deps.Store.Get(ctx, key)
		if err != nil {
			continue
		}
		g := guestRef{Type: t, VMID: vmid}
		var doc struct {
			Node     string `json:"node"`
			Name     string `json:"name"`
			Hostname string `json:"hostname"`
		}
		_ = json.Unmarshal(e.Value, &doc)
		g.Node, g.Name = doc.Node, doc.Name
		if t == api.GuestLXC {
			g.Name = doc.Hostname
		}
		return g, true
	}
	return guestRef{}, false
}

// localGuests lists the guests whose config names this node.
func (m *Module) localGuests(ctx context.Context) ([]guestRef, error) {
	es, err := m.deps.Store.List(ctx, store.PrefixGuests)
	if err != nil {
		return nil, err
	}
	var out []guestRef
	for _, e := range es {
		parts := strings.Split(strings.Trim(e.Key, "/"), "/") // guests/<type>/<vmid>/config
		if len(parts) != 4 || parts[3] != "config" {
			continue
		}
		vmid, err := api.ParseVMID(parts[2])
		if err != nil {
			continue
		}
		var doc struct {
			Node     string `json:"node"`
			Name     string `json:"name"`
			Hostname string `json:"hostname"`
			Template bool   `json:"template"`
		}
		if json.Unmarshal(e.Value, &doc) != nil || doc.Node != m.node {
			continue
		}
		g := guestRef{Type: api.GuestType(parts[1]), VMID: vmid, Node: doc.Node, Name: doc.Name}
		if g.Type == api.GuestLXC {
			g.Name = doc.Hostname
		}
		if g.Type != api.GuestQEMU && g.Type != api.GuestLXC {
			continue
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VMID < out[j].VMID })
	return out, nil
}

// lockGuest sets config.lock = lock by CAS (the tasks.Manager lock
// protocol, ARCHITECTURE §14) and returns the release function.
func (m *Module) lockGuest(ctx context.Context, g guestRef, lock string) (func(), error) {
	key := store.KeyVM(int(g.VMID))
	if g.Type == api.GuestLXC {
		key = store.KeyCT(int(g.VMID))
	}
	for range 5 {
		e, err := m.deps.Store.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(e.Value, &doc); err != nil {
			return nil, err
		}
		var cur string
		_ = json.Unmarshal(doc["lock"], &cur)
		if cur != "" {
			return nil, api.Locked("%s %d is locked (%s)", kindName(g.Type), g.VMID, cur)
		}
		doc["lock"], _ = json.Marshal(lock)
		b, _ := json.Marshal(doc)
		if _, err := m.deps.Store.Put(ctx, key, b, e.Revision); err != nil {
			if api.IsCode(err, api.CodeConflict) {
				continue
			}
			return nil, err
		}
		return func() { m.unlockGuest(context.WithoutCancel(ctx), key, lock) }, nil
	}
	return nil, api.Conflict("%s %d: concurrent modification", kindName(g.Type), g.VMID)
}

func (m *Module) unlockGuest(ctx context.Context, key, lock string) {
	for range 5 {
		e, err := m.deps.Store.Get(ctx, key)
		if err != nil {
			return
		}
		var doc map[string]json.RawMessage
		if json.Unmarshal(e.Value, &doc) != nil {
			return
		}
		var cur string
		_ = json.Unmarshal(doc["lock"], &cur)
		if cur != lock {
			return
		}
		delete(doc, "lock")
		b, _ := json.Marshal(doc)
		if _, err := m.deps.Store.Put(ctx, key, b, e.Revision); err == nil || !api.IsCode(err, api.CodeConflict) {
			return
		}
	}
}

func kindName(t api.GuestType) string {
	if t == api.GuestLXC {
		return "CT"
	}
	return "VM"
}

// publish sends an event on the bus.
func (m *Module) publish(typ, id string, data any) {
	if m.deps == nil || m.deps.Events == nil {
		return
	}
	ev := api.Event{Type: typ, Node: m.node, ID: id, Time: m.Now()}
	if data != nil {
		ev.Data, _ = json.Marshal(data)
	}
	m.deps.Events.Publish(ev)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
