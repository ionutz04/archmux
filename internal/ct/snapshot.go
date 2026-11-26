// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// snapDoc is stored at store.KeyCTSnapshot: the snapshot metadata plus the
// config at snapshot time (restored on rollback).
type snapDoc struct {
	api.Snapshot
	Config api.CTConfig `json:"config"`
}

var snapNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,39}$`)

func (m *Module) loadSnapshots(ctx context.Context, vmid api.VMID) ([]snapDoc, error) {
	entries, err := m.deps.Store.List(ctx, fmt.Sprintf("/guests/lxc/%d/snapshots/", vmid))
	if err != nil {
		return nil, err
	}
	out := make([]snapDoc, 0, len(entries))
	for _, e := range entries {
		var d snapDoc
		if err := json.Unmarshal(e.Value, &d); err != nil {
			continue
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		ti, tj := out[i].SnapTime, out[j].SnapTime
		if ti == nil || tj == nil {
			return out[i].Name < out[j].Name
		}
		return ti.Before(*tj)
	})
	return out, nil
}

func (m *Module) loadSnapshot(ctx context.Context, vmid api.VMID, name string) (snapDoc, error) {
	e, err := m.deps.Store.Get(ctx, store.KeyCTSnapshot(int(vmid), name))
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return snapDoc{}, api.NotFound("snapshot %s of CT %d not found", name, vmid)
		}
		return snapDoc{}, err
	}
	var d snapDoc
	return d, json.Unmarshal(e.Value, &d)
}

func (m *Module) listSnapshots(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	if _, _, err := m.loadCT(r.Context(), vmid); err != nil {
		return nil, err
	}
	snaps, err := m.loadSnapshots(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	out := make([]api.Snapshot, 0, len(snaps)+1)
	for _, s := range snaps {
		out = append(out, s.Snapshot)
	}
	cur := api.Snapshot{Name: "current", Description: "You are here!", Current: true}
	if len(snaps) > 0 {
		cur.Parent = snaps[len(snaps)-1].Name
	}
	return append(out, cur), nil
}

// checkSnapshotable verifies every owned volume supports snapshots.
func (m *Module) checkSnapshotable(ctx context.Context, c api.CTConfig) error {
	for _, v := range ownedVolumes(c) {
		f, err := m.Storage.Features(ctx, v)
		if err != nil {
			return err
		}
		if !f.Snapshot {
			return api.NotSupported("volume %s does not support snapshots (use a btrfs, lvmthin or zfspool storage)", v)
		}
	}
	return nil
}

type snapshotRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

func (m *Module) createSnapshot(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	var req snapshotRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	if !snapNameRe.MatchString(req.Name) || req.Name == "current" {
		return nil, api.Validation(map[string]string{"name": "must match ^[A-Za-z][A-Za-z0-9_-]{0,39}$ and not be \"current\""})
	}
	c, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	if _, err := m.loadSnapshot(r.Context(), vmid, req.Name); err == nil {
		return nil, api.Conflict("snapshot %s already exists", req.Name)
	}
	if err := m.checkSnapshotable(r.Context(), c); err != nil {
		return nil, err
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vzsnapshot", User: r.Principal.ID(), VMID: vmid, Lock: api.LockSnapshot},
		func(ctx context.Context, log tasks.Logger) error { return m.doSnapshot(ctx, vmid, req, log) })
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) doSnapshot(ctx context.Context, vmid api.VMID, req snapshotRequest, log tasks.Logger) error {
	c, _, err := m.loadCT(ctx, vmid)
	if err != nil {
		return err
	}
	prev, _ := m.loadSnapshots(ctx, vmid)
	in, err := m.lxc.info(ctx, vmid)
	if err != nil {
		return err
	}
	if in.State == "RUNNING" {
		log.Printf("freezing CT %d", vmid)
		if err := m.lxc.freeze(ctx, vmid); err != nil {
			return err
		}
		defer func() {
			if err := m.lxc.unfreeze(context.WithoutCancel(ctx), vmid); err != nil {
				log.Printf("warning: unfreeze: %v", err)
			}
		}()
	}
	var done []string
	for _, v := range ownedVolumes(c) {
		log.Printf("snapshot %s@%s", v, req.Name)
		if err := m.Storage.Snapshot(ctx, v, req.Name); err != nil {
			for _, d := range done {
				_ = m.Storage.SnapshotDelete(context.WithoutCancel(ctx), d, req.Name)
			}
			return err
		}
		done = append(done, v)
	}
	now := time.Now().UTC()
	doc := snapDoc{Snapshot: api.Snapshot{Name: req.Name, Description: req.Description, SnapTime: &now}}
	if len(prev) > 0 {
		doc.Parent = prev[len(prev)-1].Name
	}
	c.Lock, c.Digest = "", ""
	doc.Config = c
	b, _ := json.Marshal(doc)
	if _, err := m.deps.Store.Put(ctx, store.KeyCTSnapshot(int(vmid), req.Name), b, store.MustNotExist); err != nil {
		for _, d := range done {
			_ = m.Storage.SnapshotDelete(context.WithoutCancel(ctx), d, req.Name)
		}
		return err
	}
	m.publish("guest.config", vmid, nil)
	return nil
}

func (m *Module) deleteSnapshot(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	name := r.PathValue("snapname")
	if _, _, err := m.loadCT(r.Context(), vmid); err != nil {
		return nil, err
	}
	if _, err := m.loadSnapshot(r.Context(), vmid, name); err != nil {
		return nil, err
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vzdelsnapshot", User: r.Principal.ID(), VMID: vmid, Lock: api.LockSnapshot},
		func(ctx context.Context, log tasks.Logger) error {
			d, err := m.loadSnapshot(ctx, vmid, name)
			if err != nil {
				return err
			}
			for _, v := range ownedVolumes(d.Config) {
				log.Printf("delete snapshot %s@%s", v, name)
				if err := m.Storage.SnapshotDelete(ctx, v, name); err != nil && !api.IsCode(err, api.CodeNotFound) {
					return err
				}
			}
			err = m.deps.Store.Delete(ctx, store.KeyCTSnapshot(int(vmid), name), store.AnyRevision)
			m.publish("guest.config", vmid, nil)
			return err
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) rollbackSnapshot(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	vmid, err := r.VMID()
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
	if _, _, err := m.loadCT(r.Context(), vmid); err != nil {
		return nil, err
	}
	if _, err := m.loadSnapshot(r.Context(), vmid, name); err != nil {
		return nil, err
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vzrollback", User: r.Principal.ID(), VMID: vmid, Lock: api.LockRollback},
		func(ctx context.Context, log tasks.Logger) error {
			if err := m.doRollback(ctx, vmid, name, log); err != nil {
				return err
			}
			if req.Start {
				// The rollback lock is still held; start after clearing it.
				if _, err := m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
					if c.Lock == api.LockRollback {
						c.Lock = ""
					}
					return nil
				}); err != nil {
					return err
				}
				return m.doStart(ctx, vmid, log)
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) doRollback(ctx context.Context, vmid api.VMID, name string, log tasks.Logger) error {
	d, err := m.loadSnapshot(ctx, vmid, name)
	if err != nil {
		return err
	}
	if in, err := m.lxc.info(ctx, vmid); err == nil && in.State != "STOPPED" {
		log.Printf("stopping CT %d", vmid)
		if err := m.lxc.stop(ctx, vmid); err != nil {
			return err
		}
	}
	for _, v := range ownedVolumes(d.Config) {
		log.Printf("rollback %s@%s", v, name)
		if err := m.Storage.SnapshotRollback(ctx, v, name); err != nil {
			return err
		}
	}
	if _, err := m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
		lock := c.Lock
		*c = d.Config
		c.Lock = lock
		c.VMID, c.Node = vmid, m.node
		return nil
	}); err != nil {
		return err
	}
	_ = m.deps.Store.Delete(ctx, store.KeyCTPending(int(vmid)), store.AnyRevision)
	log.Printf("CT %d rolled back to %s", vmid, name)
	return nil
}

// snapshotNames lists snapshot names (used by clone/move checks).
func (m *Module) snapshotNames(ctx context.Context, vmid api.VMID) []string {
	snaps, _ := m.loadSnapshots(ctx, vmid)
	var out []string
	for _, s := range snaps {
		out = append(out, s.Name)
	}
	return out
}
