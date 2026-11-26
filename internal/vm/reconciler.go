// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"encoding/json"
	"fmt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/store"
)

// reconciler implements apply.Reconciler for kind "vm" (POST /apply and
// the resources: section of archmox.yaml). Desired objects are partial
// VMConfigs: only the keys present are compared and changed.
type reconciler struct{ m *Module }

func (r *reconciler) Kind() string { return "vm" }
func (r *reconciler) Order() int   { return apply.OrderGuests }

type desiredVM struct {
	raw  map[string]json.RawMessage
	vmid api.VMID
	node string
}

func (r *reconciler) decode(desired []json.RawMessage) ([]desiredVM, error) {
	out := make([]desiredVM, 0, len(desired))
	for i, d := range desired {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(d, &raw); err != nil {
			return nil, api.BadRequest("vms[%d]: %v", i, err)
		}
		var probe api.VMConfig
		if err := json.Unmarshal(d, &probe); err != nil {
			return nil, api.BadRequest("vms[%d]: %v", i, err)
		}
		if probe.VMID == 0 {
			return nil, api.BadRequest("vms[%d]: vmid is required", i)
		}
		out = append(out, desiredVM{raw: raw, vmid: probe.VMID, node: probe.Node})
	}
	return out, nil
}

func (r *reconciler) Plan(ctx context.Context, desired []json.RawMessage, owner string, prune bool) ([]api.ApplyChange, error) {
	ds, err := r.decode(desired)
	if err != nil {
		return nil, err
	}
	var changes []api.ApplyChange
	listed := map[api.VMID]bool{}
	for _, d := range ds {
		listed[d.vmid] = true
		if d.node != "" && d.node != r.m.deps.Node {
			continue
		}
		cur, _, err := r.m.loadConfig(ctx, d.vmid)
		if err != nil {
			if !api.IsCode(err, api.CodeNotFound) {
				return nil, err
			}
			changes = append(changes, api.ApplyChange{Kind: "vm", ID: d.vmid.String(), Action: "create"})
			continue
		}
		fields, pending, err := r.diff(cur, d)
		if err != nil {
			return nil, err
		}
		if len(fields) == 0 {
			changes = append(changes, api.ApplyChange{Kind: "vm", ID: d.vmid.String(), Action: "noop"})
			continue
		}
		changes = append(changes, api.ApplyChange{Kind: "vm", ID: d.vmid.String(), Action: "update", Fields: fields, Pending: pending})
	}
	if prune {
		cfgs, err := r.m.listConfigs(ctx, r.m.deps.Node)
		if err != nil {
			return nil, err
		}
		for _, c := range cfgs {
			if c.ManagedBy == owner && !listed[c.VMID] {
				changes = append(changes, api.ApplyChange{Kind: "vm", ID: c.VMID.String(), Action: "delete"})
			}
		}
	}
	return changes, nil
}

// keepAllocatedSlots: in a declarative object a disk volume "<storage>:<GiB>"
// (and a NIC without a MAC, see below)
// (or ":0" with import_from) only allocates when the slot is new. For a slot
// that already exists the current volume, size and format stay, so a second
// run is a no-op instead of "disks.virtio0: size must be > 0" or a
// re-allocation (found live with ansible playbooks/vms.yml).
func keepAllocatedSlots(cur, next *api.VMConfig) {
	for slot, d := range next.Disks {
		old, had := cur.Disks[slot]
		if !had || old.Volume == "" || old.Volume == "none" {
			continue
		}
		if _, _, ok := parseAllocVolume(d.Volume); !ok {
			continue
		}
		if _, _, oldAlloc := parseAllocVolume(old.Volume); oldAlloc {
			continue
		}
		d.Volume, d.SizeB = old.Volume, old.SizeB
		if d.Format == "" {
			d.Format = old.Format
		}
		next.Disks[slot] = d
	}
	// A NIC without a MAC keeps its current one; otherwise every run
	// generated a new MAC and reported a (pending) change.
	for slot, n := range next.Nets {
		if old, had := cur.Nets[slot]; had && n.MAC == "" && old.MAC != "" {
			n.MAC = old.MAC
			next.Nets[slot] = n
		}
	}
}

// diff computes field changes of a partial desired object against cur.
func (r *reconciler) diff(cur *api.VMConfig, d desiredVM) (map[string]string, bool, error) {
	b, _ := json.Marshal(d.raw)
	var patch map[string]json.RawMessage
	_ = json.Unmarshal(b, &patch)
	delete(patch, "vmid")
	delete(patch, "node")
	delete(patch, "digest")
	next, err := applyPatch(cur, patch, nil)
	if err != nil {
		return nil, false, err
	}
	keepAllocatedSlots(cur, next)
	next.ManagedBy = cur.ManagedBy
	applyDefaults(next)
	curMap, nextMap := toMap(cur), toMap(next)
	keys := diffKeys(curMap, nextMap)
	fields := map[string]string{}
	pending := false
	for _, k := range keys {
		ov, _ := getKey(curMap, k)
		nv, _ := getKey(nextMap, k)
		oj, _ := json.Marshal(ov)
		nj, _ := json.Marshal(nv)
		if k == "cloudinit" {
			oj, nj = []byte(`"..."`), []byte(`"..."`)
		}
		fields[k] = fmt.Sprintf("%s => %s", oj, nj)
		if classifyKey(k, cur, next) == liveNo {
			pending = true
		}
	}
	return fields, pending, nil
}

func (r *reconciler) Apply(ctx context.Context, changes []api.ApplyChange, desired []json.RawMessage, owner string, logf func(string, ...any)) error {
	ds, err := r.decode(desired)
	if err != nil {
		return err
	}
	byID := map[string]desiredVM{}
	for _, d := range ds {
		byID[d.vmid.String()] = d
	}
	for _, ch := range changes {
		if ch.Kind != "vm" {
			continue
		}
		switch ch.Action {
		case "create":
			d := byID[ch.ID]
			var cfg api.VMConfig
			b, _ := json.Marshal(d.raw)
			if err := json.Unmarshal(b, &cfg); err != nil {
				return err
			}
			cfg.ManagedBy = owner
			if err := r.create(ctx, &cfg, logf); err != nil {
				return fmt.Errorf("vm %s: %w", ch.ID, err)
			}
			logf("vm %s created", ch.ID)
		case "update":
			d := byID[ch.ID]
			cur, rev, err := r.m.loadConfig(ctx, d.vmid)
			if err != nil {
				return err
			}
			b, _ := json.Marshal(d.raw)
			var patch map[string]json.RawMessage
			_ = json.Unmarshal(b, &patch)
			delete(patch, "vmid")
			delete(patch, "node")
			delete(patch, "digest")
			next, err := applyPatch(cur, patch, nil)
			if err != nil {
				return err
			}
			keepAllocatedSlots(cur, next)
			next.ManagedBy = owner
			applyDefaults(next)
			if err := validateConfig(next); err != nil {
				return err
			}
			if err := r.m.allocateDisks(ctx, next, "", logfLogger{logf}); err != nil {
				return err
			}
			pending, err := r.m.loadPending(ctx, cur.VMID)
			if err != nil {
				return err
			}
			res, err := r.m.applyUpdate(ctx, cur, rev, next, pending)
			if err != nil {
				return fmt.Errorf("vm %s: %w", ch.ID, err)
			}
			logf("vm %s updated (live: %v, pending: %v)", ch.ID, res.AppliedLive, res.Pending)
		case "delete":
			vmid, err := api.ParseVMID(ch.ID)
			if err != nil {
				return err
			}
			cfg, _, err := r.m.loadConfig(ctx, vmid)
			if err != nil {
				return err
			}
			if err := r.m.destroy(ctx, cfg, true, false, logfLogger{logf}); err != nil {
				return fmt.Errorf("vm %s: %w", ch.ID, err)
			}
			logf("vm %s deleted", ch.ID)
		}
	}
	return nil
}

// create runs the create flow synchronously (the apply engine runs us
// inside a task already).
func (r *reconciler) create(ctx context.Context, cfg *api.VMConfig, logf func(string, ...any)) error {
	m := r.m
	applyDefaults(cfg)
	if err := validateConfig(cfg); err != nil {
		return err
	}
	machine, err := m.lv.pinMachine(ctx, cfg.Machine)
	if err != nil {
		return err
	}
	cfg.Machine = machine
	if cfg.Name == "" {
		cfg.Name = "vm" + cfg.VMID.String()
	}
	vmid, err := m.allocVMID(ctx, cfg.VMID, cfg.Name)
	if err != nil {
		return err
	}
	cfg.VMID = vmid
	cfg.Node = m.deps.Node
	cfg.Lock = api.LockCreate
	cfg.Libvirt = api.LibvirtBinding{DomainName: m.deps.Config.Libvirt.DomainPrefix + vmid.String(), UUID: randomUUID()}
	if _, err := m.saveConfig(ctx, cfg, store.MustNotExist); err != nil {
		_ = m.releaseVMID(ctx, vmid)
		return err
	}
	if err := m.create(ctx, cfg, "", logfLogger{logf}); err != nil {
		m.undoCreate(context.Background(), cfg)
		return err
	}
	return nil
}

type logfLogger struct{ f func(string, ...any) }

func (l logfLogger) Printf(format string, args ...any) { l.f(format, args...) }
func (l logfLogger) Progress(float64)                  {}
