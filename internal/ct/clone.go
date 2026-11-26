// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"fmt"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

type cloneRequest struct {
	NewID       api.VMID `json:"newid"`
	Name        string   `json:"name,omitempty"`
	Full        *bool    `json:"full,omitempty"`
	Storage     string   `json:"storage,omitempty"`
	Target      string   `json:"target,omitempty"`
	Description string   `json:"description,omitempty"`
}

func (m *Module) clone(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	var req cloneRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	if req.Target != "" && req.Target != m.node {
		return nil, api.NotSupported("clone to another node is not supported")
	}
	if req.NewID == 0 {
		return nil, api.Validation(map[string]string{"newid": "required"})
	}
	if req.NewID < api.MinVMID || req.NewID > api.MaxVMID {
		return nil, api.Validation(map[string]string{"newid": "out of range"})
	}
	src, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	full := !src.Template
	if req.Full != nil {
		full = *req.Full
	}
	if !full && !src.Template {
		return nil, api.BadRequest("linked clones need a template source (convert CT %d with POST .../template)", vmid)
	}
	if !full && req.Storage != "" {
		return nil, api.BadRequest("a linked clone stays on the source storage; omit storage or use full=true")
	}
	if !src.Template {
		if st := m.status(r.Context(), src); st.Status != api.StatusStopped {
			return nil, api.Conflict("CT %d must be stopped to clone it", vmid)
		}
	}
	if src.Lock != "" {
		return nil, api.Locked("CT %d is locked (%s)", vmid, src.Lock)
	}
	if err := r.Check("/vms", auth.VMAllocate); err != nil {
		if err2 := r.Check("/vms/"+req.NewID.String(), auth.VMAllocate); err2 != nil {
			return nil, err
		}
	}
	for _, v := range ownedVolumes(src) {
		f, err := m.Storage.Features(r.Context(), v)
		if err != nil {
			return nil, err
		}
		if !full && !f.LinkedClone {
			return nil, api.NotSupported("volume %s does not support linked clones; use full=true", v)
		}
		if full && !f.Clone {
			return nil, api.NotSupported("volume %s can't be cloned", v)
		}
		st := req.Storage
		if st == "" {
			if vid, err := api.ParseVolID(v); err == nil {
				st = vid.Storage
			}
		}
		if err := r.Check("/storage/"+st, auth.DatastoreAllocateSpace); err != nil {
			return nil, err
		}
	}
	for slot, mp := range src.MountPoints {
		if strings.HasPrefix(mp.Volume, "/") && !r.Principal.IsRoot() {
			return nil, api.Forbidden("%s: cloning a bind mount needs root@pam", slot)
		}
	}

	name := req.Name
	if name == "" {
		name = src.Hostname
	}
	newid, err := m.allocVMID(r.Context(), req.NewID, name)
	if err != nil {
		return nil, err
	}
	dst := src
	dst.VMID = newid
	dst.Node = m.node
	dst.Hostname = name
	dst.Template = false
	dst.Protection = false
	dst.ManagedBy = ""
	dst.Lock = api.LockCreate
	dst.Digest = ""
	if req.Description != "" {
		dst.Description = req.Description
	}
	dst.RootFS.Volume = ""
	dst.MountPoints = map[string]api.MountPoint{}
	for k, v := range src.MountPoints {
		if !strings.HasPrefix(v.Volume, "/") {
			v.Volume = ""
		}
		dst.MountPoints[k] = v
	}
	dst.Nets = map[string]api.CTNICConfig{}
	for k, n := range src.Nets {
		n.MAC = randomMAC()
		dst.Nets[k] = n
	}
	if err := normalize(&dst); err != nil {
		m.releaseVMID(r.Context(), newid)
		return nil, err
	}
	if _, err := m.saveCT(r.Context(), dst, store.MustNotExist); err != nil {
		m.releaseVMID(r.Context(), newid)
		if api.IsCode(err, api.CodeConflict) {
			return nil, api.Conflict("CT %d already exists", newid)
		}
		return nil, err
	}
	// The source is locked for a full clone of a non-template CT (it must
	// stay stopped); templates are read-only, so they can be cloned in parallel.
	lock := ""
	if !src.Template {
		lock = api.LockClone
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vzclone", ID: newid.String(), User: r.Principal.ID(), VMID: vmid, Lock: lock},
		func(ctx context.Context, log tasks.Logger) error {
			return m.runClone(ctx, src, dst, full, req.Storage, log)
		})
	if err != nil {
		m.abortCreate(r.Context(), newid, nil, nopLog{})
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) runClone(ctx context.Context, src, dst api.CTConfig, full bool, targetStorage string, log tasks.Logger) (err error) {
	var allocated []string
	defer func() {
		if err != nil {
			m.abortCreate(context.WithoutCancel(ctx), dst.VMID, allocated, log)
		}
	}()
	cloneVol := func(v string) (string, error) {
		kind := "linked"
		if full {
			kind = "full"
		}
		log.Printf("%s clone of %s", kind, v)
		return m.Storage.Clone(ctx, v, dst.VMID, !full, targetStorage)
	}
	nv, err := cloneVol(src.RootFS.Volume)
	if err != nil {
		return fmt.Errorf("rootfs: %w", err)
	}
	allocated = append(allocated, nv)
	dst.RootFS.Volume = nv
	for _, slot := range sortedSlots(src.MountPoints) {
		mp := src.MountPoints[slot]
		if strings.HasPrefix(mp.Volume, "/") {
			continue
		}
		nv, err := cloneVol(mp.Volume)
		if err != nil {
			return fmt.Errorf("%s: %w", slot, err)
		}
		allocated = append(allocated, nv)
		x := dst.MountPoints[slot]
		x.Volume = nv
		dst.MountPoints[slot] = x
	}
	if _, err := m.updateCT(ctx, dst.VMID, func(c *api.CTConfig) error {
		lock := c.Lock
		*c = dst
		c.Lock = lock
		return nil
	}); err != nil {
		return err
	}
	if err := m.prepare(ctx, dst, setupOptions{}, log); err != nil {
		return err
	}
	_, err = m.updateCT(ctx, dst.VMID, func(c *api.CTConfig) error {
		if c.Lock == api.LockCreate {
			c.Lock = ""
		}
		return nil
	})
	if err == nil {
		log.Printf("CT %d cloned to %d", src.VMID, dst.VMID)
	}
	return err
}
