// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/apply"
	"archmox.dev/archmox/internal/tasks"
)

// reconciler implements apply.Reconciler for kind "ct".
//
// Scope: containers declared by VMID are updated in place (only the fields
// present in the desired object are compared, as PUT config does) and,
// with prune, containers whose managed_by equals the owner and that are
// not listed are destroyed (they must be stopped). Creating containers
// needs an ostemplate, which CTConfig does not carry, so a declared CT
// that does not exist is reported as an error; create it with
// POST /nodes/{node}/lxc (the Ansible module does this) and apply then
// keeps it in shape.
type reconciler struct{ m *Module }

var _ apply.Reconciler = (*reconciler)(nil)

func (rc *reconciler) Kind() string { return "ct" }
func (rc *reconciler) Order() int   { return apply.OrderGuests }

// desiredCT is one desired object with the keys it sets.
type desiredCT struct {
	VMID api.VMID
	Body map[string]json.RawMessage
}

func parseDesired(raw []json.RawMessage) ([]desiredCT, error) {
	out := make([]desiredCT, 0, len(raw))
	for i, r := range raw {
		var c api.CTConfig
		if _, err := decodeStrict(r, &c); err != nil {
			return nil, fmt.Errorf("cts[%d]: %w", i, err)
		}
		if c.VMID < api.MinVMID {
			return nil, fmt.Errorf("cts[%d]: vmid is required", i)
		}
		var body map[string]json.RawMessage
		_ = json.Unmarshal(r, &body)
		for _, k := range []string{"vmid", "node", "lock", "digest", "unprivileged", "template", "rootfs"} {
			delete(body, k)
		}
		out = append(out, desiredCT{VMID: c.VMID, Body: body})
	}
	return out, nil
}

// planOne computes the changed keys of one desired CT without side effects.
func (rc *reconciler) planOne(ctx context.Context, d desiredCT, owner string) (api.ApplyChange, error) {
	ch := api.ApplyChange{Kind: "ct", ID: d.VMID.String(), Action: "noop"}
	cur, _, err := rc.m.loadCT(ctx, d.VMID)
	if api.IsCode(err, api.CodeNotFound) {
		return ch, fmt.Errorf("ct %d does not exist: create it with POST /nodes/{node}/lxc (apply can't create containers: no ostemplate in CTConfig)", d.VMID)
	}
	if err != nil {
		return ch, err
	}
	body := map[string]json.RawMessage{}
	for k, v := range d.Body {
		body[k] = v
	}
	if owner != "" {
		body["managed_by"], _ = json.Marshal(owner)
	}
	base := cur
	if p, _, _ := rc.m.loadPending(ctx, d.VMID); p != nil {
		base = *p
	}
	desired, err := mergeUpdate(base, body, nil)
	if err != nil {
		return ch, err
	}
	desired.VMID, desired.Node, desired.Lock = cur.VMID, cur.Node, cur.Lock
	desired.Unprivileged, desired.Template, desired.RootFS = cur.Unprivileged, cur.Template, cur.RootFS
	keepMACs(&desired, base)
	keys := diffKeys(base, desired)
	if len(keys) == 0 {
		return ch, nil
	}
	ch.Action = "update"
	ch.Fields = map[string]string{}
	fb, fd := flatten(base), flatten(desired)
	pending := false
	running := rc.m.status(ctx, cur).Status != api.StatusStopped
	for _, k := range keys {
		ch.Fields[k] = fmt.Sprintf("%s => %s", short(fb[k]), short(fd[k]))
		if running && !liveKeys[k] {
			pending = true
		}
	}
	ch.Pending = pending
	return ch, nil
}

func short(v json.RawMessage) string {
	if v == nil {
		return "(unset)"
	}
	s := string(v)
	if len(s) > 80 {
		s = s[:77] + "..."
	}
	return s
}

func (rc *reconciler) Plan(ctx context.Context, desired []json.RawMessage, owner string, prune bool) ([]api.ApplyChange, error) {
	if err := rc.m.ready(); err != nil {
		if len(desired) == 0 && !prune {
			return nil, nil
		}
		return nil, err
	}
	ds, err := parseDesired(desired)
	if err != nil {
		return nil, err
	}
	var out []api.ApplyChange
	listed := map[api.VMID]bool{}
	for _, d := range ds {
		listed[d.VMID] = true
		ch, err := rc.planOne(ctx, d, owner)
		if err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	if prune && owner != "" {
		entries, err := rc.m.deps.Store.List(ctx, "/guests/lxc/")
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Key, "/config") {
				continue
			}
			var c api.CTConfig
			if json.Unmarshal(e.Value, &c) != nil || c.Node != rc.m.node || listed[c.VMID] || c.ManagedBy != owner {
				continue
			}
			out = append(out, api.ApplyChange{Kind: "ct", ID: c.VMID.String(), Action: "delete"})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (rc *reconciler) Apply(ctx context.Context, changes []api.ApplyChange, desired []json.RawMessage, owner string, logf func(string, ...any)) error {
	ds, err := parseDesired(desired)
	if err != nil {
		return err
	}
	byID := map[string]desiredCT{}
	for _, d := range ds {
		byID[d.VMID.String()] = d
	}
	for _, ch := range changes {
		if ch.Kind != "ct" {
			continue
		}
		switch ch.Action {
		case "update":
			d, ok := byID[ch.ID]
			if !ok {
				continue
			}
			body := map[string]json.RawMessage{}
			for k, v := range d.Body {
				body[k] = v
			}
			if owner != "" {
				body["managed_by"], _ = json.Marshal(owner)
			}
			res, err := rc.m.updateConfig(ctx, d.VMID, body, nil)
			if err != nil {
				return fmt.Errorf("ct %d: %w", d.VMID, err)
			}
			logf("ct %d updated (live: %v, pending: %v)", d.VMID, res.AppliedLive, res.Pending)
		case "delete":
			vmid, err := api.ParseVMID(ch.ID)
			if err != nil {
				return err
			}
			c, _, err := rc.m.loadCT(ctx, vmid)
			if err != nil {
				return err
			}
			if c.ManagedBy != owner || owner == "" {
				return fmt.Errorf("ct %d is not managed by %q", vmid, owner)
			}
			if c.Protection {
				return fmt.Errorf("ct %d is protected", vmid)
			}
			if rc.m.status(ctx, c).Status != api.StatusStopped {
				return fmt.Errorf("ct %d is running; stop it before pruning", vmid)
			}
			if err := rc.m.destroy(ctx, vmid, logfLogger(logf)); err != nil {
				return fmt.Errorf("ct %d: %w", vmid, err)
			}
		}
	}
	return nil
}

type logfLogger func(string, ...any)

func (l logfLogger) Printf(f string, a ...any) { l(f, a...) }
func (l logfLogger) Progress(float64)          {}

var _ tasks.Logger = logfLogger(nil)
