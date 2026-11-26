// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"encoding/json"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

// AllocVMID reserves a VMID cluster-wide (/cluster/vmids/<vmid>). want == 0
// picks the lowest free ID in the local node's vmid_range.
func (n *Node) AllocVMID(ctx context.Context, want api.VMID, typ api.GuestType, name, node string) (api.VMID, error) {
	if typ != api.GuestQEMU && typ != api.GuestLXC {
		return 0, api.BadRequest("invalid guest type %q", typ)
	}
	if node == "" {
		node = n.id.Name
	}
	n.vmidMu.Lock()
	defer n.vmidMu.Unlock()
	if want != 0 {
		if want < api.MinVMID || want > api.MaxVMID {
			return 0, api.BadRequest("vmid %d out of range %d..%d", want, api.MinVMID, api.MaxVMID)
		}
		entry := api.GuestIndexEntry{VMID: want, Type: typ, Node: node, Name: name}
		if _, err := n.store.Put(ctx, store.KeyVMIDIndex(int(want)), mustJSON(entry), store.MustNotExist); err != nil {
			if api.IsCode(err, api.CodeConflict) {
				return 0, api.Conflict("vmid %d is already in use", want)
			}
			return 0, err
		}
		return want, nil
	}
	for attempt := 0; attempt < 5; attempt++ {
		id, err := n.nextFreeVMID(ctx)
		if err != nil {
			return 0, err
		}
		entry := api.GuestIndexEntry{VMID: id, Type: typ, Node: node, Name: name}
		_, err = n.store.Put(ctx, store.KeyVMIDIndex(int(id)), mustJSON(entry), store.MustNotExist)
		if err == nil {
			return id, nil
		}
		if !api.IsCode(err, api.CodeConflict) {
			return 0, err
		}
		if err := n.store.ReadBarrier(ctx); err != nil {
			return 0, err
		}
	}
	return 0, api.Conflict("could not allocate a free vmid")
}

// nextFreeVMID returns the lowest unused id in the local vmid_range.
func (n *Node) nextFreeVMID(ctx context.Context) (api.VMID, error) {
	entries, err := n.store.List(ctx, "/cluster/vmids/")
	if err != nil {
		return 0, err
	}
	used := make(map[api.VMID]bool, len(entries))
	for _, e := range entries {
		var g api.GuestIndexEntry
		if json.Unmarshal(e.Value, &g) == nil {
			used[g.VMID] = true
		}
	}
	lo, hi := api.VMID(n.cfg.Node.VMIDRange[0]), api.VMID(n.cfg.Node.VMIDRange[1])
	for id := lo; id <= hi; id++ {
		if !used[id] {
			return id, nil
		}
	}
	return 0, api.Conflict("no free vmid in range %d..%d", lo, hi)
}

// ReleaseVMID frees a reservation; a missing entry is not an error.
func (n *Node) ReleaseVMID(ctx context.Context, vmid api.VMID) error {
	err := n.store.Delete(ctx, store.KeyVMIDIndex(int(vmid)), store.AnyRevision)
	if err != nil && api.IsCode(err, api.CodeNotFound) {
		return nil
	}
	return err
}

// vmidFree reports whether an id is unused (GET /cluster/nextid?vmid=).
func (n *Node) vmidFree(ctx context.Context, vmid api.VMID) (bool, error) {
	_, err := n.store.Get(ctx, store.KeyVMIDIndex(int(vmid)))
	if err == nil {
		return false, nil
	}
	if api.IsCode(err, api.CodeNotFound) {
		return true, nil
	}
	return false, err
}
