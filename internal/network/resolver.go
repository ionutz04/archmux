// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"encoding/json"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

var _ Resolver = (*Module)(nil)

// Resolve maps a network ID on the local node to a NIC attachment. Only
// applied configs count (pending bridges do not exist yet). A libvirt
// network that archmox does not manage yet (e.g. "default" before
// adoption) still resolves, read-only.
func (m *Module) Resolve(ctx context.Context, id string) (Attachment, error) {
	if err := m.ready(); err != nil {
		return Attachment{}, err
	}
	e, err := m.st.Get(ctx, store.KeyNetwork(m.node, id))
	if err == nil {
		var c api.NetworkConfig
		if err := json.Unmarshal(e.Value, &c); err != nil {
			return Attachment{}, err
		}
		switch c.Type {
		case api.NetBridge:
			return Attachment{Kind: "bridge", Bridge: c.ID, VLANAware: c.VLANAware, MTU: c.MTU}, nil
		case api.NetLibvirt:
			a := Attachment{Kind: "network", LibvirtNetwork: lvName(c)}
			if c.Libvirt != nil {
				a.Bridge = c.Libvirt.Bridge
			}
			if a.Bridge == "" {
				if n, err := m.lv.GetNetwork(ctx, a.LibvirtNetwork); err == nil {
					if lv, _, err := ParseLibvirtNetwork(n.XML); err == nil {
						a.Bridge = lv.Bridge
					}
				}
			}
			return a, nil
		default:
			return Attachment{}, api.NotSupported("network %s is a %s; guests attach to bridges or libvirt networks", id, c.Type)
		}
	}
	if !api.IsCode(err, api.CodeNotFound) {
		return Attachment{}, err
	}
	if m.lv != nil {
		if n, lerr := m.lv.GetNetwork(ctx, id); lerr == nil {
			a := Attachment{Kind: "network", LibvirtNetwork: n.Name}
			if lv, _, err := ParseLibvirtNetwork(n.XML); err == nil {
				a.Bridge = lv.Bridge
			}
			return a, nil
		}
	}
	return Attachment{}, api.NotFound("network %s not found on node %s", id, m.node)
}

func (m *Module) applied(ctx context.Context) (map[string]api.NetworkConfig, error) {
	st, err := m.load(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]api.NetworkConfig{}
	for id, a := range st.applied {
		out[id] = a.cfg
	}
	return out, nil
}

// FindByBridge returns the archmox network whose host bridge is bridge
// (an archmox bridge or a registered libvirt network's bridge).
func (m *Module) FindByBridge(ctx context.Context, bridge string) (string, bool, error) {
	if err := m.ready(); err != nil {
		return "", false, err
	}
	all, err := m.applied(ctx)
	if err != nil {
		return "", false, err
	}
	for _, id := range sortedKeys(all) {
		c := all[id]
		if c.Type == api.NetBridge && c.ID == bridge {
			return id, true, nil
		}
		if c.Type == api.NetLibvirt && c.Libvirt != nil && c.Libvirt.Bridge == bridge {
			return id, true, nil
		}
	}
	return "", false, nil
}

// FindByLibvirtNetwork returns the archmox network registered for a libvirt network.
func (m *Module) FindByLibvirtNetwork(ctx context.Context, name string) (string, bool, error) {
	if err := m.ready(); err != nil {
		return "", false, err
	}
	all, err := m.applied(ctx)
	if err != nil {
		return "", false, err
	}
	for _, id := range sortedKeys(all) {
		c := all[id]
		if c.Type == api.NetLibvirt && lvName(c) == name {
			return id, true, nil
		}
	}
	return "", false, nil
}

// RegisterLibvirt records an existing libvirt network (adoption). It stores
// baseXML and a NetworkConfig marked adopted; libvirt is not changed. It is
// idempotent: registering the same network again returns the stored config.
func (m *Module) RegisterLibvirt(ctx context.Context, name string, baseXML string) (api.NetworkConfig, error) {
	if err := m.ready(); err != nil {
		return api.NetworkConfig{}, err
	}
	if !libvirtNameRe.MatchString(name) {
		return api.NetworkConfig{}, api.BadRequest("invalid libvirt network name %q", name)
	}
	lv, _, err := ParseLibvirtNetwork(baseXML)
	if err != nil {
		return api.NetworkConfig{}, api.BadRequest("network XML: %v", err)
	}
	if lv.Name != "" && lv.Name != name {
		return api.NetworkConfig{}, api.BadRequest("XML describes network %q, not %q", lv.Name, name)
	}
	lv.Name = name
	lv.Adopted = true
	m.mu.Lock()
	defer m.mu.Unlock()
	e, err := m.st.Get(ctx, store.KeyNetwork(m.node, name))
	if err == nil {
		var c api.NetworkConfig
		if err := json.Unmarshal(e.Value, &c); err != nil {
			return api.NetworkConfig{}, err
		}
		if c.Type == api.NetLibvirt && lvName(c) == name {
			c.Digest = digest(e.Revision)
			return c, nil
		}
		return api.NetworkConfig{}, api.Conflict("network ID %s is already used by a %s", name, c.Type)
	}
	if !api.IsCode(err, api.CodeNotFound) {
		return api.NetworkConfig{}, err
	}
	if _, perr := m.st.Get(ctx, keyPending(m.node, name)); perr == nil {
		return api.NetworkConfig{}, api.Conflict("network ID %s has a pending host interface change", name)
	}
	c := api.NetworkConfig{ID: name, Node: m.node, Type: api.NetLibvirt, Libvirt: lv, ManagedBy: "adopt"}
	if m.lv != nil {
		if n, err := m.lv.GetNetwork(ctx, name); err == nil {
			c.Autostart = n.Autostart
		}
	}
	cb, _ := json.Marshal(c)
	xb, _ := json.Marshal(baseXML)
	rev, err := m.st.Txn(ctx, []store.Op{
		{Key: store.KeyNetwork(m.node, name), Value: cb, ExpectRev: store.MustNotExist},
		{Key: store.KeyNetworkBaseXML(m.node, name), Value: xb, ExpectRev: store.AnyRevision},
	})
	if err != nil {
		return api.NetworkConfig{}, err
	}
	m.publish(name)
	c.Digest = digest(rev)
	return c, nil
}

// UnregisterLibvirt is the inverse of RegisterLibvirt (adoption release):
// it deletes the NetworkConfig and base XML of an adopted libvirt network.
// libvirt is not changed. It fails with conflict while guests on this node
// use the network or when the network was not adopted; a network that is
// not registered is not an error.
func (m *Module) UnregisterLibvirt(ctx context.Context, name string) error {
	if err := m.ready(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, err := m.st.Get(ctx, store.KeyNetwork(m.node, name))
	if api.IsCode(err, api.CodeNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var c api.NetworkConfig
	if err := json.Unmarshal(e.Value, &c); err != nil {
		return err
	}
	if c.Type != api.NetLibvirt || c.Libvirt == nil || !c.Libvirt.Adopted {
		return api.Conflict("network %s is not an adopted libvirt network", name)
	}
	users, err := m.guestsUsing(ctx, name)
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return api.Conflict("network %s is used by guests %v", name, users)
	}
	ops := []store.Op{{Key: store.KeyNetwork(m.node, name), ExpectRev: e.Revision}}
	if _, err := m.st.Get(ctx, store.KeyNetworkBaseXML(m.node, name)); err == nil {
		ops = append(ops, store.Op{Key: store.KeyNetworkBaseXML(m.node, name), ExpectRev: store.AnyRevision})
	}
	if _, err := m.st.Txn(ctx, ops); err != nil {
		return err
	}
	m.publish(name)
	return nil
}
