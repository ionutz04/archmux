// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// ConfigUpdate is the body of PUT .../config responses (OpenAPI ConfigUpdate).
type ConfigUpdate struct {
	Changed     bool     `json:"changed"`
	Digest      string   `json:"digest,omitempty"`
	AppliedLive []string `json:"applied_live,omitempty"`
	Pending     []string `json:"pending,omitempty"`
	UPID        api.UPID `json:"upid,omitempty"`
}

// immutableKeys can't be changed through PUT config.
var immutableKeys = map[string]string{
	"vmid":         "fixed",
	"node":         "fixed",
	"unprivileged": "can't be changed after create",
	"lock":         "use POST .../unlock",
	"template":     "use POST .../template",
	"rootfs":       "use POST .../resize or .../move_volume",
}

// liveKeys take effect on a running CT without a restart.
var liveKeys = map[string]bool{
	"description": true, "tags": true, "onboot": true, "startup": true, "protection": true,
	"memory": true, "swap": true, "cores": true, "cpulimit": true, "cpuunits": true, "managed_by": true,
}

// flatten turns a config into comparable keys: top-level JSON keys, with
// nets and mountpoints expanded per slot (net0, mp1). lock and digest are
// dropped.
func flatten(c api.CTConfig) map[string]json.RawMessage {
	b, _ := json.Marshal(c)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	delete(m, "lock")
	delete(m, "digest")
	delete(m, "nets")
	delete(m, "mountpoints")
	for k, v := range c.Nets {
		m[k], _ = json.Marshal(v)
	}
	for k, v := range c.MountPoints {
		m[k], _ = json.Marshal(v)
	}
	return m
}

// diffKeys returns the flattened keys whose values differ.
func diffKeys(a, b api.CTConfig) []string {
	fa, fb := flatten(a), flatten(b)
	set := map[string]bool{}
	for k, v := range fa {
		if w, ok := fb[k]; !ok || !bytes.Equal(v, w) {
			set[k] = true
		}
	}
	for k := range fb {
		if _, ok := fa[k]; !ok {
			set[k] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func isSlotKey(k string) bool {
	return (strings.HasPrefix(k, "net") || strings.HasPrefix(k, "mp")) && slotIndex(k) >= 0 && k != "nets"
}

// mergeUpdate applies a PUT body to base and returns the desired config.
// nets/mountpoints merge per slot (null removes a slot); "delete" removes
// keys or slots (net0, mp1) and resets them to their zero value.
func mergeUpdate(base api.CTConfig, body map[string]json.RawMessage, del []string) (api.CTConfig, error) {
	if _, ok := body["ostemplate"]; ok { // create only: ignored for existing containers
		nb := make(map[string]json.RawMessage, len(body))
		for k, v := range body {
			if k != "ostemplate" {
				nb[k] = v
			}
		}
		body = nb
	}
	base.OSTemplate = ""
	b, _ := json.Marshal(base)
	var doc map[string]json.RawMessage
	_ = json.Unmarshal(b, &doc)
	mergeSlots := func(key string, raw json.RawMessage) error {
		var cur, upd map[string]json.RawMessage
		_ = json.Unmarshal(doc[key], &cur)
		if cur == nil {
			cur = map[string]json.RawMessage{}
		}
		if err := json.Unmarshal(raw, &upd); err != nil {
			return api.BadRequest("%s: %v", key, err)
		}
		for slot, v := range upd {
			if string(v) == "null" {
				delete(cur, slot)
			} else {
				cur[slot] = v
			}
		}
		doc[key], _ = json.Marshal(cur)
		return nil
	}
	for k, v := range body {
		switch k {
		case "nets", "mountpoints":
			if err := mergeSlots(k, v); err != nil {
				return base, err
			}
		default:
			doc[k] = v
		}
	}
	for _, k := range del {
		switch {
		case strings.HasPrefix(k, "net") && isSlotKey(k):
			_ = mergeSlots("nets", json.RawMessage(`{"`+k+`":null}`))
		case strings.HasPrefix(k, "mp") && isSlotKey(k):
			_ = mergeSlots("mountpoints", json.RawMessage(`{"`+k+`":null}`))
		default:
			if _, ok := doc[k]; !ok {
				return base, api.BadRequest("delete: unknown key %q", k)
			}
			delete(doc, k)
		}
	}
	nb, _ := json.Marshal(doc)
	var out api.CTConfig
	dec := json.NewDecoder(bytes.NewReader(nb))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return base, api.BadRequest("invalid config: %v", err)
	}
	return out, nil
}

// revertKeys copies flattened keys from cur into desired.
func revertKeys(desired, cur api.CTConfig, keys []string) (api.CTConfig, error) {
	if len(keys) == 0 {
		return desired, nil
	}
	body := map[string]json.RawMessage{}
	var del []string
	fc := flatten(cur)
	for _, k := range keys {
		v, ok := fc[k]
		switch {
		case isSlotKey(k) && strings.HasPrefix(k, "net"):
			if !ok {
				v = json.RawMessage("null")
			}
			body["nets"] = json.RawMessage(fmt.Sprintf(`{%q:%s}`, k, v))
		case isSlotKey(k):
			if !ok {
				v = json.RawMessage("null")
			}
			body["mountpoints"] = json.RawMessage(fmt.Sprintf(`{%q:%s}`, k, v))
		case ok:
			body[k] = v
		default:
			del = append(del, k)
		}
		if len(body) > 0 || len(del) > 0 {
			var err error
			if desired, err = mergeUpdate(desired, body, del); err != nil {
				return desired, err
			}
			body, del = map[string]json.RawMessage{}, nil
		}
	}
	return desired, nil
}

func (m *Module) putConfig(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	data, err := readBody(r)
	if err != nil {
		return nil, err
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, api.BadRequest("invalid JSON body: %v", err)
	}
	authz := func(cur, desired api.CTConfig, changed []string, newVols map[string]string) error {
		if err := m.checkUpdatePrivs(r, cur, desired, changed); err != nil {
			return err
		}
		return m.checkAreaPrivs(requestAuth(r), desired, newVols)
	}
	return m.updateConfig(r.Context(), vmid, body, authz)
}

// authzFunc checks the privileges for a config change (nil = trusted caller).
type authzFunc func(cur, desired api.CTConfig, changed []string, newVols map[string]string) error

// updateConfig applies a PUT-config style body ("delete", "revert" and
// "digest" keys included). Stopped CTs get the change directly; on a
// running CT live keys are applied now and the rest is kept pending.
func (m *Module) updateConfig(ctx context.Context, vmid api.VMID, body map[string]json.RawMessage, authz authzFunc) (ConfigUpdate, error) {
	var del, rev []string
	if raw, ok := body["delete"]; ok {
		if err := json.Unmarshal(raw, &del); err != nil {
			return ConfigUpdate{}, api.BadRequest("delete: %v", err)
		}
		delete(body, "delete")
	}
	if raw, ok := body["revert"]; ok {
		if err := json.Unmarshal(raw, &rev); err != nil {
			return ConfigUpdate{}, api.BadRequest("revert: %v", err)
		}
		delete(body, "revert")
	}
	var wantDigest string
	if raw, ok := body["digest"]; ok {
		_ = json.Unmarshal(raw, &wantDigest)
		delete(body, "digest")
	}
	cur, curRev, err := m.loadCT(ctx, vmid)
	if err != nil {
		return ConfigUpdate{}, err
	}
	if wantDigest != "" && wantDigest != cur.Digest {
		return ConfigUpdate{}, api.Conflict("config digest mismatch (changed by someone else)")
	}
	if cur.Lock != "" {
		return ConfigUpdate{}, api.Locked("CT %d is locked (%s)", vmid, cur.Lock)
	}
	var cv map[string]json.RawMessage
	cb, _ := json.Marshal(cur)
	_ = json.Unmarshal(cb, &cv)
	for k := range body {
		if why, ok := immutableKeys[k]; ok {
			if !jsonEqual(cv[k], body[k]) {
				return ConfigUpdate{}, api.Validation(map[string]string{k: why})
			}
			delete(body, k)
		}
	}
	for _, k := range del {
		if _, ok := immutableKeys[k]; ok {
			return ConfigUpdate{}, api.Validation(map[string]string{k: "can't be deleted"})
		}
	}
	pend, _, err := m.loadPending(ctx, vmid)
	if err != nil {
		return ConfigUpdate{}, err
	}
	base := cur
	if pend != nil {
		base = *pend
		base.Lock, base.Digest = cur.Lock, cur.Digest
	}
	desired, err := mergeUpdate(base, body, del)
	if err != nil {
		return ConfigUpdate{}, err
	}
	if desired, err = revertKeys(desired, cur, rev); err != nil {
		return ConfigUpdate{}, err
	}
	desired.VMID, desired.Node, desired.Lock = cur.VMID, cur.Node, cur.Lock
	desired.Unprivileged, desired.Template, desired.RootFS = cur.Unprivileged, cur.Template, cur.RootFS
	keepMACs(&desired, base)
	if err := normalize(&desired); err != nil {
		return ConfigUpdate{}, err
	}
	changed := diffKeys(cur, desired)
	st := m.status(ctx, cur)
	running := st.Status != api.StatusStopped

	// Mount point volumes: allocate new ones, free removed ones.
	newVols := map[string]string{}
	for _, k := range changed {
		if !strings.HasPrefix(k, "mp") || !isSlotKey(k) {
			continue
		}
		old, had := cur.MountPoints[k]
		nw, has := desired.MountPoints[k]
		if has && (!had || old.Volume != nw.Volume) {
			if st, size, ok := parseNewVolume(nw.Volume); ok {
				newVols[k] = st
				nw.SizeB = size
				desired.MountPoints[k] = nw
			} else if !strings.HasPrefix(nw.Volume, "/") {
				return ConfigUpdate{}, api.Validation(map[string]string{k: `volume must be "<storage>:<GiB>" or an absolute host path`})
			}
		}
		if had && (!has || old.Volume != nw.Volume) && !strings.HasPrefix(old.Volume, "/") {
			if running {
				return ConfigUpdate{}, api.Conflict("%s: stop the CT before removing a storage volume", k)
			}
			if len(m.snapshotNames(ctx, vmid)) > 0 {
				return ConfigUpdate{}, api.Conflict("%s: the CT has snapshots that reference %s", k, old.Volume)
			}
		}
	}
	if authz != nil {
		if err := authz(cur, desired, changed, newVols); err != nil {
			return ConfigUpdate{}, err
		}
	}
	if len(newVols) > 0 && m.Storage == nil {
		return ConfigUpdate{}, api.Unavailable("storage manager not available")
	}
	for _, n := range desired.Nets {
		if _, err := m.resolveBridge(ctx, n.Network); err != nil {
			return ConfigUpdate{}, err
		}
	}
	uid, gid := 0, 0
	if cur.Unprivileged && len(newVols) > 0 {
		im, err := m.subids.Ensure()
		if err != nil {
			return ConfigUpdate{}, err
		}
		uid, gid = im.UIDBase, im.GIDBase
	}
	for _, slot := range sortedSlots(newVols) {
		mp := desired.MountPoints[slot]
		vol, _, err := m.allocVolume(ctx, vmid, newVols[slot], mp.SizeB, uid, gid, nopLog{})
		if err != nil {
			return ConfigUpdate{}, fmt.Errorf("%s: %w", slot, err)
		}
		mp.Volume = vol
		desired.MountPoints[slot] = mp
	}
	changed = diffKeys(cur, desired)
	res := ConfigUpdate{}
	// Changed compares with the previous desired state (pending if any).
	baseChanged := len(diffKeys(base, desired)) > 0

	if !running {
		for _, k := range changed {
			if old, ok := cur.MountPoints[k]; ok && !strings.HasPrefix(old.Volume, "/") {
				if nw, has := desired.MountPoints[k]; !has || nw.Volume != old.Volume {
					if err := m.Storage.Free(ctx, old.Volume); err != nil {
						return ConfigUpdate{}, fmt.Errorf("free %s: %w", old.Volume, err)
					}
				}
			}
		}
		nrev := curRev
		if len(changed) > 0 {
			if nrev, err = m.saveCT(ctx, desired, curRev); err != nil {
				return ConfigUpdate{}, err
			}
		}
		if pend != nil {
			_ = m.deps.Store.Delete(ctx, store.KeyCTPending(int(vmid)), store.AnyRevision)
		}
		res.Changed = len(changed) > 0 || pend != nil
		res.Digest = digest(nrev)
		return res, nil
	}

	// Running: apply live keys now, keep the rest pending.
	live := cur
	var pendingKeys []string
	for _, k := range changed {
		if liveKeys[k] {
			res.AppliedLive = append(res.AppliedLive, k)
		} else {
			pendingKeys = append(pendingKeys, k)
		}
	}
	nrev := curRev
	if len(res.AppliedLive) > 0 {
		if live, err = revertKeys(cur, desired, res.AppliedLive); err != nil {
			return ConfigUpdate{}, err
		}
		live.Lock = cur.Lock
		if err := m.applyLiveLimits(ctx, cur, live); err != nil {
			return ConfigUpdate{}, err
		}
		if nrev, err = m.saveCT(ctx, live, curRev); err != nil {
			return ConfigUpdate{}, err
		}
	}
	if len(pendingKeys) > 0 {
		desired.Lock, desired.Digest = "", ""
		b, _ := json.Marshal(desired)
		if _, err := m.deps.Store.Put(ctx, store.KeyCTPending(int(vmid)), b, store.AnyRevision); err != nil {
			return ConfigUpdate{}, err
		}
	} else if pend != nil {
		_ = m.deps.Store.Delete(ctx, store.KeyCTPending(int(vmid)), store.AnyRevision)
	}
	res.Pending = pendingKeys
	res.Changed = baseChanged || (pend != nil && len(pendingKeys) == 0)
	res.Digest = digest(nrev)
	return res, nil
}

func jsonEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return bytes.Equal(a, b)
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

// checkUpdatePrivs maps changed keys to the privileges Proxmox requires.
func (m *Module) checkUpdatePrivs(r *server.Request, cur, desired api.CTConfig, changed []string) error {
	path := "/vms/" + cur.VMID.String()
	for _, k := range changed {
		var p auth.Priv
		switch {
		case k == "memory" || k == "swap":
			p = auth.VMConfigMemory
		case k == "cores" || k == "cpulimit" || k == "cpuunits":
			p = auth.VMConfigCPU
		case strings.HasPrefix(k, "net") && isSlotKey(k):
			p = auth.VMConfigNetwork
		case strings.HasPrefix(k, "mp") && isSlotKey(k):
			p = auth.VMConfigDisk
		case k == "features":
			if !r.Principal.IsRoot() {
				f := desired.Features
				if f.Fuse || f.Mknod || f.Mount != "" || f.Keyctl != cur.Features.Keyctl && !cur.Unprivileged {
					return api.Forbidden("features other than nesting/keyctl need root@pam")
				}
			}
			p = auth.VMConfigOptions
		default:
			p = auth.VMConfigOptions
		}
		if err := r.Check(path, p); err != nil {
			return err
		}
	}
	return nil
}

// applyLiveLimits writes changed cgroup limits of a running container.
func (m *Module) applyLiveLimits(ctx context.Context, old, nw api.CTConfig) error {
	if old.MemoryMiB != nw.MemoryMiB && nw.MemoryMiB > 0 {
		if err := m.lxc.setCgroup(ctx, nw.VMID, "memory.max", strconv.FormatInt(int64(nw.MemoryMiB)<<20, 10)); err != nil {
			return err
		}
	}
	if old.SwapMiB != nw.SwapMiB {
		if err := m.lxc.setCgroup(ctx, nw.VMID, "memory.swap.max", strconv.FormatInt(int64(nw.SwapMiB)<<20, 10)); err != nil {
			return err
		}
	}
	if cpuMax(old) != cpuMax(nw) {
		v := cpuMax(nw)
		if v == "" {
			v = "max 100000"
		}
		if err := m.lxc.setCgroup(ctx, nw.VMID, "cpu.max", v); err != nil {
			return err
		}
	}
	if old.CPUUnits != nw.CPUUnits {
		v := nw.CPUUnits
		if v == 0 {
			v = 100
		}
		if err := m.lxc.setCgroup(ctx, nw.VMID, "cpu.weight", strconv.Itoa(v)); err != nil {
			return err
		}
	}
	return nil
}

func (m *Module) getPending(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	cur, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	pend, _, err := m.loadPending(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	fc := flatten(cur)
	var fp map[string]json.RawMessage
	if pend != nil {
		fp = flatten(*pend)
	}
	keys := map[string]bool{}
	for k := range fc {
		keys[k] = true
	}
	for k := range fp {
		keys[k] = true
	}
	out := []api.PendingChange{}
	for _, k := range sortedKeys(keys) {
		pc := api.PendingChange{Key: k, Value: fc[k]}
		if fp != nil {
			nv, ok := fp[k]
			switch {
			case !ok:
				pc.Delete = true
			case !bytes.Equal(nv, fc[k]):
				pc.Pending = nv
			}
		}
		out = append(out, pc)
	}
	return out, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------- template

func (m *Module) toTemplate(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	c, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	if c.Template {
		return nil, api.Conflict("CT %d is already a template", vmid)
	}
	if st := m.status(r.Context(), c); st.Status != api.StatusStopped {
		return nil, api.Conflict("CT %d must be stopped", vmid)
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vztemplate", User: r.Principal.ID(), VMID: vmid, Lock: api.LockDisk},
		func(ctx context.Context, log tasks.Logger) error {
			pend, _, err := m.loadPending(ctx, vmid)
			if err != nil {
				return err
			}
			_, err = m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
				if pend != nil {
					lock := c.Lock
					*c = *pend
					c.Lock, c.VMID, c.Node = lock, vmid, m.node
				}
				c.Template = true
				return nil
			})
			_ = m.deps.Store.Delete(ctx, store.KeyCTPending(int(vmid)), store.AnyRevision)
			log.Printf("CT %d is now a template", vmid)
			return err
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

// keepMACs keeps a NIC's MAC address when an update omits hwaddr.
func keepMACs(desired *api.CTConfig, base api.CTConfig) {
	for slot, n := range desired.Nets {
		if old, ok := base.Nets[slot]; ok && n.MAC == "" {
			n.MAC = old.MAC
			desired.Nets[slot] = n
		}
	}
}
