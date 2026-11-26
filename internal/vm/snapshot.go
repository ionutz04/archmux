// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// Snapshots use libvirt's snapshot API (internal qcow2 snapshots; with RAM
// state when the guest runs). The config at snapshot time is stored at
// /guests/qemu/<vmid>/snapshots/<name> and restored on rollback.

type snapReq struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	VMState     bool   `json:"vmstate,omitempty"`
}

type snapDoc struct {
	Name        string       `json:"name"`
	Description string       `json:"description,omitempty"`
	SnapTime    time.Time    `json:"snaptime"`
	VMState     bool         `json:"vmstate"`
	Config      api.VMConfig `json:"config"`
}

func (m *Module) hSnapList(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	return m.listSnapshots(r.Context(), cfg)
}

func (m *Module) listSnapshots(ctx context.Context, cfg *api.VMConfig) ([]api.Snapshot, error) {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return []api.Snapshot{{Name: "current", Current: true, Description: "You are here!"}}, nil
		}
		return nil, err
	}
	snaps, _, err := l.DomainListAllSnapshots(d, 1, 0)
	if err != nil {
		return nil, lvErr(err)
	}
	current := ""
	if cs, err := l.DomainSnapshotCurrent(d, 0); err == nil {
		current = cs.Name
	}
	out := make([]api.Snapshot, 0, len(snaps)+1)
	for _, s := range snaps {
		snap := api.Snapshot{Name: s.Name}
		if x, err := l.DomainSnapshotGetXMLDesc(s, 0); err == nil {
			if n, err := ParseXML(x); err == nil {
				snap.Description = n.Child("description").Str()
				if t, err := strconv.ParseInt(strings.TrimSpace(n.Child("creationTime").Str()), 10, 64); err == nil {
					tt := time.Unix(t, 0).UTC()
					snap.SnapTime = &tt
				}
				snap.Parent = n.Child("parent").Child("name").Str()
				snap.VMState = n.Child("memory").Attr("snapshot") == "internal" || n.Child("memory").Attr("snapshot") == "external"
			}
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SnapTime == nil || out[j].SnapTime == nil {
			return out[i].Name < out[j].Name
		}
		return out[i].SnapTime.Before(*out[j].SnapTime)
	})
	out = append(out, api.Snapshot{Name: "current", Current: true, Parent: current, Description: "You are here!"})
	return out, nil
}

func (m *Module) hSnapGet(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("snapname")
	snaps, err := m.listSnapshots(r.Context(), cfg)
	if err != nil {
		return nil, err
	}
	for _, s := range snaps {
		if s.Name == name {
			return s, nil
		}
	}
	return nil, api.NotFound("snapshot %s not found", name)
}

func (m *Module) hSnapCreate(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	var req snapReq
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	if !snapNameR.MatchString(req.Name) || req.Name == "current" {
		return nil, api.BadRequest("invalid snapshot name %q", req.Name)
	}
	for _, d := range cfg.Disks {
		if strings.HasPrefix(d.Volume, api.PathStorage+":") && d.Media != "cdrom" {
			return nil, api.NotSupported("disk %s is outside every storage; snapshots are disabled until it is moved", d.Volume)
		}
	}
	return m.startTask(r, "qmsnapshot", cfg.VMID, api.LockSnapshot, func(ctx context.Context, log tasks.Logger) error {
		return m.snapshotCreate(ctx, cfg, req, log)
	})
}

func (m *Module) snapshotCreate(ctx context.Context, cfg *api.VMConfig, req snapReq, log tasks.Logger) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	st, _, _ := l.DomainGetState(d, 0)
	running := isActive(libvirt.DomainState(st))
	x := El("domainsnapshot").Add(El("name").T(req.Name))
	if req.Description != "" {
		x.Add(El("description").T(req.Description))
	}
	var flags uint32
	if running && !req.VMState {
		// libvirt internal snapshots of a running guest always include the
		// RAM state; a disk-only internal snapshot needs the guest paused.
		log.Printf("running guest: snapshot includes the RAM state")
		req.VMState = true
	}
	if !running {
		x.Add(El("memory", "snapshot", "no"))
	}
	if _, err := l.DomainSnapshotCreateXML(d, x.String(), flags); err != nil {
		return lvErr(err)
	}
	saved := *cfg
	saved.Lock = ""
	doc := snapDoc{Name: req.Name, Description: req.Description, SnapTime: time.Now().UTC(), VMState: req.VMState && running, Config: saved}
	b, _ := json.Marshal(doc)
	if _, err := m.deps.Store.Put(ctx, store.KeyVMSnapshot(int(cfg.VMID), req.Name), b, store.AnyRevision); err != nil {
		return err
	}
	log.Printf("snapshot %s created", req.Name)
	return nil
}

func (m *Module) hSnapDelete(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("snapname")
	return m.startTask(r, "qmdelsnapshot", cfg.VMID, api.LockSnapshot, func(ctx context.Context, log tasks.Logger) error {
		l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
		if err != nil {
			return err
		}
		s, err := l.DomainSnapshotLookupByName(d, name, 0)
		if err != nil {
			return lvErr(err)
		}
		if err := l.DomainSnapshotDelete(s, 0); err != nil {
			return lvErr(err)
		}
		if err := m.deps.Store.Delete(ctx, store.KeyVMSnapshot(int(cfg.VMID), name), store.AnyRevision); err != nil && !api.IsCode(err, api.CodeNotFound) {
			return err
		}
		log.Printf("snapshot %s deleted", name)
		return nil
	})
}

func (m *Module) hSnapRollback(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("snapname")
	var req struct {
		Start bool `json:"start,omitempty"`
	}
	if r.HTTP.ContentLength != 0 {
		if err := r.Decode(&req); err != nil {
			return nil, err
		}
	}
	return m.startTask(r, "qmrollback", cfg.VMID, api.LockRollback, func(ctx context.Context, log tasks.Logger) error {
		return m.snapshotRollback(ctx, cfg, name, req.Start, log)
	})
}

func (m *Module) snapshotRollback(ctx context.Context, cfg *api.VMConfig, name string, start bool, log tasks.Logger) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	s, err := l.DomainSnapshotLookupByName(d, name, 0)
	if err != nil {
		return lvErr(err)
	}
	// Restore the config saved with the snapshot first so the persistent
	// definition libvirt reverts to matches what archmox believes.
	if e, err := m.deps.Store.Get(ctx, store.KeyVMSnapshot(int(cfg.VMID), name)); err == nil {
		var doc snapDoc
		if json.Unmarshal(e.Value, &doc) == nil && doc.Config.VMID == cfg.VMID {
			restored := doc.Config
			restored.Lock = cfg.Lock
			restored.Libvirt = cfg.Libvirt
			restored.Node = cfg.Node
			if _, err := m.saveConfig(ctx, &restored, store.AnyRevision); err != nil {
				return err
			}
			*cfg = restored
			log.Printf("config restored from snapshot %s", name)
		}
	}
	var flags uint32
	if start {
		flags |= uint32(libvirt.DomainSnapshotRevertRunning)
	}
	if err := l.DomainRevertToSnapshot(s, flags); err != nil {
		// libvirt refuses reverts that change the config without FORCE
		if api.IsCode(lvErr(err), api.CodeConflict) || strings.Contains(err.Error(), "force") {
			log.Printf("retrying revert with force")
			err = l.DomainRevertToSnapshot(s, flags|uint32(libvirt.DomainSnapshotRevertForce))
		}
		if err != nil {
			return lvErr(err)
		}
	}
	if fresh, err := m.lv.xmlInactive(ctx, cfg.Libvirt.DomainName); err == nil {
		_ = m.saveBase(ctx, cfg.VMID, fresh)
	}
	_ = m.savePending(ctx, cfg.VMID, nil)
	log.Printf("rolled back to snapshot %s", name)
	m.publish(EventGuestConfig, cfg.VMID, cfg)
	return nil
}
