// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// ConfigUpdate is the body of PUT .../config (OpenAPI ConfigUpdate).
type ConfigUpdate struct {
	Changed     bool     `json:"changed"`
	Digest      string   `json:"digest,omitempty"`
	AppliedLive []string `json:"applied_live,omitempty"`
	Pending     []string `json:"pending,omitempty"`
	UPID        api.UPID `json:"upid,omitempty"`
}

func (m *Module) hGetConfig(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	redactConfig(cfg)
	if q := r.HTTP.URL.Query().Get("current"); q == "true" || q == "1" {
		p, err := m.loadPending(r.Context(), cfg.VMID)
		if err != nil {
			return nil, err
		}
		return liveView(cfg, p)
	}
	return cfg, nil
}

func redactConfig(cfg *api.VMConfig) {
	if cfg.CloudInit != nil && cfg.CloudInit.Password != "" {
		cfg.CloudInit.Password = "**********"
	}
}

// liveView applies the pending doc in reverse: the config as the running
// guest sees it.
func liveView(cfg *api.VMConfig, p *pendingDoc) (*api.VMConfig, error) {
	if len(p.Live) == 0 {
		return cfg, nil
	}
	mm := toMap(cfg)
	for k, v := range p.Live {
		if v == nil || string(v) == "null" {
			delKey(mm, k)
			continue
		}
		var g any
		_ = json.Unmarshal(v, &g)
		setKey(mm, k, g)
	}
	out, err := fromMap(mm)
	if err != nil {
		return nil, err
	}
	out.Digest = cfg.Digest
	return out, nil
}

func (m *Module) hPending(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	p, err := m.loadPending(r.Context(), cfg.VMID)
	if err != nil {
		return nil, err
	}
	redactConfig(cfg)
	desired := toMap(cfg)
	out := []api.PendingChange{}
	for k, live := range p.Live {
		pc := api.PendingChange{Key: k}
		if live != nil && string(live) != "null" {
			pc.Value = live
		}
		if v, ok := getKey(desired, k); ok {
			pc.Pending, _ = json.Marshal(v)
		} else {
			pc.Delete = true
		}
		out = append(out, pc)
	}
	sortPending(out)
	return out, nil
}

func sortPending(p []api.PendingChange) {
	for i := range p {
		for j := i + 1; j < len(p); j++ {
			if p[j].Key < p[i].Key {
				p[i], p[j] = p[j], p[i]
			}
		}
	}
}

// updateReq is the PUT body: a partial VMConfig plus delete/revert lists.
// Decoding happens in two steps so that only the keys present in the body
// are applied (partial semantics).
type updateReq struct {
	Delete []string `json:"delete,omitempty"`
	Revert []string `json:"revert,omitempty"`
}

// areaPrivs maps a config key to the extra privilege it needs.
func areaPriv(key string) auth.Priv {
	switch {
	case strings.HasPrefix(key, "disks."):
		return auth.VMConfigDisk
	case strings.HasPrefix(key, "nets."):
		return auth.VMConfigNetwork
	case strings.HasPrefix(key, "cpu."):
		return auth.VMConfigCPU
	case strings.HasPrefix(key, "memory."):
		return auth.VMConfigMemory
	case key == "cloudinit":
		return auth.VMConfigCloudinit
	case key == "machine", key == "bios", key == "secureboot", key == "efidisk", key == "tpm", key == "ostype", strings.HasPrefix(key, "display."), strings.HasPrefix(key, "serials."):
		return auth.VMConfigHWType
	}
	return auth.VMConfigOptions
}

func (m *Module) hPutConfig(r *server.Request) (any, error) {
	cur, rev, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	raw, err := readBody(r)
	if err != nil {
		return nil, err
	}
	var lists updateReq
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(raw, &patch); err != nil {
		return nil, api.BadRequest("invalid JSON body: %v", err)
	}
	if v, ok := patch["delete"]; ok {
		_ = json.Unmarshal(v, &lists.Delete)
		delete(patch, "delete")
	}
	if v, ok := patch["revert"]; ok {
		_ = json.Unmarshal(v, &lists.Revert)
		delete(patch, "revert")
	}
	if v, ok := patch["digest"]; ok {
		var d string
		_ = json.Unmarshal(v, &d)
		if d != "" && d != cur.Digest {
			return nil, api.Conflict("digest mismatch: config was modified")
		}
		delete(patch, "digest")
	}
	for k := range patch {
		if readOnlyKeys[k] {
			return nil, api.BadRequest("%s is read-only", k)
		}
	}
	if cur.Lock != "" {
		return nil, api.Locked("VM %d is locked (%s)", cur.VMID, cur.Lock)
	}
	desired, err := applyPatch(cur, patch, lists.Delete)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	pending, err := m.loadPending(ctx, cur.VMID)
	if err != nil {
		return nil, err
	}
	for _, k := range lists.Revert {
		live, ok := pending.Live[k]
		if !ok {
			continue
		}
		dm := toMap(desired)
		if live == nil || string(live) == "null" {
			delKey(dm, k)
		} else {
			var g any
			_ = json.Unmarshal(live, &g)
			setKey(dm, k, g)
		}
		if desired, err = fromMap(dm); err != nil {
			return nil, err
		}
	}
	// preserve read-only fields and cloud-init password placeholder
	desired.VMID, desired.Node, desired.Lock, desired.Libvirt, desired.ManagedBy, desired.Digest = cur.VMID, cur.Node, cur.Lock, cur.Libvirt, cur.ManagedBy, ""
	if desired.CloudInit != nil && cur.CloudInit != nil && desired.CloudInit.Password == "**********" {
		desired.CloudInit.Password = cur.CloudInit.Password
	}
	for slot, d := range desired.Disks {
		if old, ok := cur.Disks[slot]; ok && old.Volume == d.Volume {
			d.SizeB = old.SizeB
			desired.Disks[slot] = d
		}
	}
	applyDefaults(desired)
	if err := validateConfig(desired); err != nil {
		return nil, err
	}
	changed := diffKeys(toMap(cur), toMap(desired))
	for _, k := range changed {
		if p := areaPriv(k); p != auth.VMConfigOptions {
			if err := r.Check("/vms/"+cur.VMID.String(), p); err != nil {
				return nil, api.Forbidden("%s: %v", k, err)
			}
		}
		if strings.HasPrefix(k, "nets.") {
			if n, ok := desired.Nets[strings.TrimPrefix(k, "nets.")]; ok {
				if err := r.Check("/network/"+m.deps.Node+"/"+n.Network, auth.NetworkUse); err != nil {
					return nil, api.Forbidden("%s: %v", k, err)
				}
			}
		}
	}
	if len(changed) == 0 && len(lists.Revert) == 0 {
		return ConfigUpdate{Changed: false, Digest: cur.Digest}, nil
	}
	if desired.Machine != cur.Machine {
		if desired.Machine, err = m.lv.pinMachine(ctx, desired.Machine); err != nil {
			return nil, err
		}
	}
	needsTask := false
	for slot, d := range desired.Disks {
		if st, _, ok := parseAllocVolume(d.Volume); ok {
			if err := r.Check("/storage/"+st, auth.DatastoreAllocateSpace); err != nil {
				return nil, api.Forbidden("disks.%s: %v", slot, err)
			}
			needsTask = true
		}
	}
	if needsTask {
		ref, err := m.startTask(r, "qmconfig", cur.VMID, api.LockDisk, func(ctx context.Context, log tasks.Logger) error {
			cfg, rev, err := m.loadConfig(ctx, cur.VMID)
			if err != nil {
				return err
			}
			desired.Lock = cfg.Lock
			if err := m.allocateDisks(ctx, desired, "", log); err != nil {
				return err
			}
			res, err := m.applyUpdate(ctx, cfg, rev, desired, pending)
			if err != nil {
				return err
			}
			log.Printf("applied live: %v; pending: %v", res.AppliedLive, res.Pending)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return ConfigUpdate{Changed: true, UPID: ref.(api.TaskRef).UPID}, nil
	}
	return m.applyUpdate(ctx, cur, rev, desired, pending)
}

func readBody(r *server.Request) ([]byte, error) {
	var buf strings.Builder
	b := make([]byte, 32<<10)
	for {
		n, err := r.HTTP.Body.Read(b)
		buf.Write(b[:n])
		if err != nil {
			break
		}
		if buf.Len() > 8<<20 {
			return nil, api.BadRequest("body too large")
		}
	}
	return []byte(buf.String()), nil
}

// applyPatch overlays the JSON patch on cur (object fields merge, scalars
// replace, map entries are added/replaced) and removes the delete keys.
func applyPatch(cur *api.VMConfig, patch map[string]json.RawMessage, deletes []string) (*api.VMConfig, error) {
	b, _ := json.Marshal(patch)
	desired := *cur
	desired.Disks = cloneDisks(cur.Disks)
	desired.Nets = cloneNets(cur.Nets)
	desired.Serials = cloneStrMap(cur.Serials)
	if cur.CloudInit != nil {
		ci := *cur.CloudInit
		desired.CloudInit = &ci
	}
	if cur.TPM != nil {
		t := *cur.TPM
		desired.TPM = &t
	}
	if cur.EFIDisk != nil {
		e := *cur.EFIDisk
		desired.EFIDisk = &e
	}
	// Decode strictly to reject unknown fields, then overlay.
	var probe api.VMConfig
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&probe); err != nil {
		return nil, api.BadRequest("invalid config: %v", err)
	}
	if err := json.Unmarshal(b, &desired); err != nil {
		return nil, api.BadRequest("invalid config: %v", err)
	}
	if len(deletes) > 0 {
		dm := toMap(&desired)
		for _, k := range deletes {
			if readOnlyKeys[k] {
				return nil, api.BadRequest("%s cannot be deleted", k)
			}
			if _, ok := getKey(dm, k); !ok {
				continue
			}
			delKey(dm, k)
		}
		out, err := fromMap(dm)
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	return &desired, nil
}

func cloneDisks(m map[string]api.DiskConfig) map[string]api.DiskConfig {
	out := map[string]api.DiskConfig{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneNets(m map[string]api.NICConfig) map[string]api.NICConfig {
	out := map[string]api.NICConfig{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneStrMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// liveApplicable classifies a changed key for a running guest.
type liveKind int

const (
	liveNo       liveKind = iota // needs a restart
	liveMetadata                 // no effect on the running guest; just store/define
	liveDevice                   // attach/detach/update device
	liveBalloon
)

func classifyKey(key string, cur, desired *api.VMConfig) liveKind {
	switch key {
	case "name", "description", "tags", "protection", "boot.onboot", "boot.startup", "agent.fstrim_cloned_disks", "cloudinit", "template":
		return liveMetadata
	case "memory.balloon":
		return liveBalloon
	}
	switch {
	case strings.HasPrefix(key, "disks."):
		slot := strings.TrimPrefix(key, "disks.")
		bus, _, _ := SplitDiskSlot(slot)
		old, hadOld := cur.Disks[slot]
		nw, hasNew := desired.Disks[slot]
		switch {
		case bus == "unused":
			return liveMetadata
		case hadOld && hasNew:
			// media change on a cdrom is live; everything else needs a restart
			if old.Media == "cdrom" && nw.Media == "cdrom" {
				o, n := old, nw
				o.Volume, n.Volume = "", ""
				o.SizeB, n.SizeB = 0, 0
				if o == n {
					return liveDevice
				}
			}
			return liveNo
		case bus == "virtio" || bus == "scsi":
			return liveDevice
		}
		return liveNo
	case strings.HasPrefix(key, "nets."):
		slot := strings.TrimPrefix(key, "nets.")
		old, hadOld := cur.Nets[slot]
		nw, hasNew := desired.Nets[slot]
		if hadOld && hasNew {
			// link state and rate are updatable live; anything else needs a restart
			o, n := old, nw
			o.LinkDown, n.LinkDown = false, false
			o.RateMBps, n.RateMBps = 0, 0
			o.Firewall, n.Firewall = false, false
			if jsonEqual(o, n) {
				return liveDevice
			}
			return liveNo
		}
		return liveDevice
	}
	return liveNo
}

// applyUpdate stores desired as the new config, applies hot-pluggable
// changes to a running guest, redefines the persistent definition and
// records the rest as pending.
func (m *Module) applyUpdate(ctx context.Context, cur *api.VMConfig, rev uint64, desired *api.VMConfig, pending *pendingDoc) (ConfigUpdate, error) {
	res := ConfigUpdate{Changed: true}
	st, err := m.domainState(ctx, cur)
	if err != nil {
		return res, err
	}
	curMap, desMap := toMap(cur), toMap(desired)
	changed := diffKeys(curMap, desMap)
	running := isActive(st)
	if running {
		for _, k := range changed {
			kind := classifyKey(k, cur, desired)
			switch kind {
			case liveDevice:
				if err := m.hotplug(ctx, cur, desired, k); err != nil {
					return res, fmt.Errorf("%s: %w", k, err)
				}
				res.AppliedLive = append(res.AppliedLive, k)
				delete(pending.Live, k)
			case liveBalloon:
				if err := m.setBalloon(ctx, desired); err != nil {
					return res, err
				}
				res.AppliedLive = append(res.AppliedLive, k)
				delete(pending.Live, k)
			case liveMetadata:
				res.AppliedLive = append(res.AppliedLive, k)
				delete(pending.Live, k)
			default:
				if _, already := pending.Live[k]; !already {
					if v, ok := getKey(curMap, k); ok {
						pending.Live[k], _ = json.Marshal(v)
					} else {
						pending.Live[k] = json.RawMessage("null")
					}
				}
				res.Pending = append(res.Pending, k)
			}
		}
		// A key reverted to its live value is no longer pending.
		for k, live := range pending.Live {
			v, ok := getKey(desMap, k)
			dj, _ := json.Marshal(v)
			if (!ok && string(live) == "null") || (ok && string(dj) == string(live)) {
				delete(pending.Live, k)
			}
		}
	} else {
		pending.Live = map[string]json.RawMessage{}
		res.AppliedLive = changed
	}
	if _, err := m.define(ctx, desired); err != nil {
		return res, err
	}
	nrev, err := m.saveConfig(ctx, desired, rev)
	if err != nil {
		return res, err
	}
	res.Digest = digestOf(nrev)
	if err := m.savePending(ctx, desired.VMID, pending); err != nil {
		return res, err
	}
	if len(res.Pending) > 0 {
		res.Pending = uniqueSorted(res.Pending)
	}
	m.publish(EventGuestConfig, desired.VMID, map[string]any{"vmid": desired.VMID, "pending": res.Pending, "applied_live": res.AppliedLive})
	return res, nil
}

func uniqueSorted(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sortStrings(out)
	return out
}

// hotplug attaches, detaches or updates one device of a running guest
// (LIVE|CONFIG so the persistent definition follows).
func (m *Module) hotplug(ctx context.Context, cur, desired *api.VMConfig, key string) error {
	l, d, err := m.lv.domain(ctx, cur.Libvirt.DomainName)
	if err != nil {
		return err
	}
	flags := uint32(libvirt.DomainDeviceModifyLive | libvirt.DomainDeviceModifyConfig)
	env := m.env()
	switch {
	case strings.HasPrefix(key, "disks."):
		slot := strings.TrimPrefix(key, "disks.")
		dev, bus, err := SlotTarget(slot)
		if err != nil {
			return err
		}
		nw, hasNew := desired.Disks[slot]
		_, hadOld := cur.Disks[slot]
		switch {
		case hasNew && hadOld: // cdrom media change
			src, err := env.resolveDisk(nw)
			if err != nil {
				return err
			}
			if !src.Block {
				if err := m.access.grant(ctx, []string{src.Path}, slogLogger{m.log}); err != nil {
					return err
				}
			}
			n, err := buildDisk(dev, bus, nw, src)
			if err != nil {
				return err
			}
			return lvErr(l.DomainUpdateDeviceFlags(d, n.String(), libvirt.DomainDeviceModifyFlags(flags)))
		case hasNew:
			src, err := env.resolveDisk(nw)
			if err != nil {
				return err
			}
			if !src.Block {
				if err := m.access.grant(ctx, []string{src.Path}, slogLogger{m.log}); err != nil {
					return err
				}
			}
			n, err := buildDisk(dev, bus, nw, src)
			if err != nil {
				return err
			}
			return lvErr(l.DomainAttachDeviceFlags(d, n.String(), flags))
		default:
			live, err := m.lv.xmlLive(ctx, cur.Libvirt.DomainName)
			if err != nil {
				return err
			}
			ln, err := ParseXML(live)
			if err != nil {
				return err
			}
			el := findDisk(ln.Child("devices"), dev)
			if el == nil {
				return nil
			}
			if err := l.DomainDetachDeviceFlags(d, el.String(), flags); err != nil {
				return lvErr(err)
			}
			return m.waitDetached(ctx, cur.Libvirt.DomainName, func(n *Node) bool { return findDisk(n.Child("devices"), dev) == nil })
		}
	case strings.HasPrefix(key, "nets."):
		slot := strings.TrimPrefix(key, "nets.")
		nw, hasNew := desired.Nets[slot]
		old, hadOld := cur.Nets[slot]
		switch {
		case hasNew && hadOld:
			att, err := env.resolveNIC(nw.Network)
			if err != nil {
				return err
			}
			live, err := m.lv.xmlLive(ctx, cur.Libvirt.DomainName)
			if err != nil {
				return err
			}
			ln, err := ParseXML(live)
			if err != nil {
				return err
			}
			el := findNIC(ln.Child("devices"), old.MAC)
			if el == nil {
				return api.NotFound("interface %s not found in the running guest", old.MAC)
			}
			updateNIC(el, nw, att)
			return lvErr(l.DomainUpdateDeviceFlags(d, el.String(), libvirt.DomainDeviceModifyFlags(flags)))
		case hasNew:
			att, err := env.resolveNIC(nw.Network)
			if err != nil {
				return err
			}
			return lvErr(l.DomainAttachDeviceFlags(d, buildNIC(nw, att, NICTarget(desired, slot)).String(), flags))
		default:
			live, err := m.lv.xmlLive(ctx, cur.Libvirt.DomainName)
			if err != nil {
				return err
			}
			ln, err := ParseXML(live)
			if err != nil {
				return err
			}
			el := findNIC(ln.Child("devices"), old.MAC)
			if el == nil {
				return nil
			}
			if err := l.DomainDetachDeviceFlags(d, el.String(), flags); err != nil {
				return lvErr(err)
			}
			return m.waitDetached(ctx, cur.Libvirt.DomainName, func(n *Node) bool { return findNIC(n.Child("devices"), old.MAC) == nil })
		}
	}
	return nil
}

// waitDetached polls the live XML until the device is gone (device
// removal is asynchronous: the guest must release it).
func (m *Module) waitDetached(ctx context.Context, name string, gone func(*Node) bool) error {
	deadline := time.Now().Add(15 * time.Second)
	for {
		live, err := m.lv.xmlLive(ctx, name)
		if err != nil {
			return err
		}
		n, err := ParseXML(live)
		if err != nil {
			return err
		}
		if gone(n) {
			return nil
		}
		if time.Now().After(deadline) {
			return api.Conflict("the guest did not release the device in time")
		}
		if !sleepCtx(ctx, 300*time.Millisecond) {
			return ctx.Err()
		}
	}
}

func (m *Module) setBalloon(ctx context.Context, cfg *api.VMConfig) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	target := cfg.Memory.SizeMiB
	if cfg.Memory.Balloon > 0 {
		target = cfg.Memory.Balloon
	}
	return lvErr(l.DomainSetMemoryFlags(d, uint64(target)<<10, uint32(libvirt.DomainMemLive|libvirt.DomainMemConfig)))
}
