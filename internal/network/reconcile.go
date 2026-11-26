// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"encoding/json"
	"fmt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
)

// reconciler implements apply.Reconciler for kind "network". Host
// interfaces become pending changes (ApplyChange.Pending); they go live
// with POST /nodes/{node}/network/apply. libvirt networks are created and
// updated directly. Only networks of the local node are handled: objects
// with another "node" are skipped.
type reconciler struct{ m *Module }

func (r *reconciler) Kind() string { return "network" }
func (r *reconciler) Order() int   { return apply.OrderNetwork }

type desiredNet struct {
	cfg api.NetworkConfig
	raw map[string]json.RawMessage
}

func (r *reconciler) decode(desired []json.RawMessage) ([]desiredNet, error) {
	var out []desiredNet
	seen := map[string]bool{}
	for i, d := range desired {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(d, &raw); err != nil {
			return nil, api.BadRequest("networks[%d]: %v", i, err)
		}
		c, err := overlay(api.NetworkConfig{}, raw, nil)
		if err != nil {
			return nil, api.BadRequest("networks[%d]: %v", i, err)
		}
		var node string
		if v, ok := raw["node"]; ok {
			_ = json.Unmarshal(v, &node)
		}
		if node != "" && node != r.m.node {
			continue
		}
		if c.ID == "" {
			return nil, api.Validation(map[string]string{fmt.Sprintf("networks[%d].id", i): "required"})
		}
		if seen[c.ID] {
			return nil, api.Validation(map[string]string{fmt.Sprintf("networks[%d].id", i): "duplicate"})
		}
		seen[c.ID] = true
		if c.Type == api.NetPhysical {
			continue
		}
		out = append(out, desiredNet{cfg: c, raw: raw})
	}
	return out, nil
}

func (r *reconciler) Plan(ctx context.Context, desired []json.RawMessage, owner string, prune bool) ([]api.ApplyChange, error) {
	if err := r.m.ready(); err != nil {
		return nil, err
	}
	ds, err := r.decode(desired)
	if err != nil {
		return nil, err
	}
	st, err := r.m.load(ctx)
	if err != nil {
		return nil, err
	}
	var changes []api.ApplyChange
	want := map[string]bool{}
	for _, d := range ds {
		want[d.cfg.ID] = true
		host := isHostType(d.cfg.Type)
		cur, exists, _ := st.effective(d.cfg.ID)
		if !exists {
			fields := map[string]string{}
			for k, v := range d.raw {
				if !readOnlyFields[k] {
					fields[k] = "=> " + string(v)
				}
			}
			changes = append(changes, api.ApplyChange{Kind: "network", ID: d.cfg.ID, Action: "create", Fields: fields, Pending: host})
			continue
		}
		if t, ok := d.raw["type"]; ok && string(t) != fmt.Sprintf("%q", cur.Type) {
			return nil, api.Validation(map[string]string{d.cfg.ID + ".type": "cannot change type from " + string(cur.Type)})
		}
		next, err := overlay(cur, d.raw, nil)
		if err != nil {
			return nil, err
		}
		ch := fieldChanges(cur, next, d.raw)
		if len(ch) == 0 {
			changes = append(changes, api.ApplyChange{Kind: "network", ID: d.cfg.ID, Action: "noop"})
			continue
		}
		changes = append(changes, api.ApplyChange{Kind: "network", ID: d.cfg.ID, Action: "update", Fields: ch, Pending: host})
	}
	if prune && owner != "" {
		for _, id := range sortedKeys(st.applied) {
			c := st.applied[id].cfg
			if want[id] || c.ManagedBy != owner {
				continue
			}
			if p, ok := st.pending[id]; ok && p.doc.Action == "delete" {
				continue
			}
			changes = append(changes, api.ApplyChange{Kind: "network", ID: id, Action: "delete", Pending: isHostType(c.Type)})
		}
	}
	return changes, nil
}

func (r *reconciler) Apply(ctx context.Context, changes []api.ApplyChange, desired []json.RawMessage, owner string, logf func(string, ...any)) error {
	ds, err := r.decode(desired)
	if err != nil {
		return err
	}
	byID := map[string]desiredNet{}
	for _, d := range ds {
		byID[d.cfg.ID] = d
	}
	pending := false
	for _, ch := range changes {
		if ch.Kind != "network" {
			continue
		}
		d := byID[ch.ID]
		switch ch.Action {
		case "create":
			c := d.cfg
			if _, ok := d.raw["autostart"]; !ok {
				c.Autostart = true
			}
			if err := r.m.create(ctx, c, false, owner); err != nil {
				return fmt.Errorf("network %s: %w", ch.ID, err)
			}
		case "update":
			if _, err := r.m.update(ctx, ch.ID, d.raw, nil, false, ""); err != nil {
				return fmt.Errorf("network %s: %w", ch.ID, err)
			}
		case "delete":
			if err := r.m.remove(ctx, ch.ID); err != nil {
				return fmt.Errorf("network %s: %w", ch.ID, err)
			}
		default:
			continue
		}
		if logf != nil {
			logf("network %s: %s", ch.ID, ch.Action)
		}
		pending = pending || ch.Pending
	}
	if pending && logf != nil {
		logf("host network changes are pending: apply them with POST /nodes/%s/network/apply (archmox network apply)", r.m.node)
	}
	return nil
}
