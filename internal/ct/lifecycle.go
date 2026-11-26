// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// lockDestroy is held while a CT is being destroyed.
const lockDestroy = "destroy"

// powerBlockingLocks are locks during which power operations are refused.
var powerBlockingLocks = map[string]bool{
	api.LockCreate: true, api.LockRollback: true, api.LockMigrate: true, api.LockAdopt: true, api.LockClone: true, lockDestroy: true,
}

func checkPowerLock(c api.CTConfig) error {
	if powerBlockingLocks[c.Lock] {
		return api.Locked("CT %d is locked (%s)", c.VMID, c.Lock)
	}
	return nil
}

// status builds the runtime view of a container.
func (m *Module) status(ctx context.Context, c api.CTConfig) api.CTStatus {
	st := api.CTStatus{
		VMID: c.VMID, Name: c.Hostname, Status: api.StatusStopped, Lock: c.Lock,
		CPUs: c.Cores, MaxMem: int64(c.MemoryMiB) << 20, MaxSwap: int64(c.SwapMiB) << 20, MaxDisk: c.RootFS.SizeB,
	}
	if st.CPUs == 0 {
		st.CPUs = 1
	}
	in, err := m.lxc.info(ctx, c.VMID)
	if err != nil {
		st.Status = api.StatusUnknown
		return st
	}
	st.Status = guestStatus(in.State)
	if in.PID > 0 && st.Status != api.StatusStopped {
		m.lxc.fillRuntime(&st, c, in)
	}
	return st
}

func (m *Module) getStatus(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	c, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	return m.status(r.Context(), c), nil
}

func (m *Module) listCTs(r *server.Request) (any, error) {
	entries, err := m.deps.Store.List(r.Context(), "/guests/lxc/")
	if err != nil {
		return nil, err
	}
	out := []api.CTStatus{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Key, "/config") {
			continue
		}
		var c api.CTConfig
		if err := json.Unmarshal(e.Value, &c); err != nil || c.Node != m.node {
			continue
		}
		if err := r.Check("/vms/"+c.VMID.String(), auth.VMAudit); err != nil {
			continue
		}
		out = append(out, m.status(r.Context(), c))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VMID < out[j].VMID })
	return out, nil
}

func (m *Module) getConfig(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	c, _, err := m.loadCT(r.Context(), vmid)
	return c, err
}

type powerRequest struct {
	Timeout   int  `json:"timeout,omitempty"`
	ForceStop bool `json:"force_stop,omitempty"`
}

func (m *Module) power(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	var req powerRequest
	if r.HTTP.ContentLength != 0 {
		if err := r.Decode(&req); err != nil {
			return nil, err
		}
	}
	c, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	if err := checkPowerLock(c); err != nil {
		return nil, err
	}
	timeout := time.Duration(req.Timeout) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(c.Startup.Down) * time.Second
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	var typ string
	var fn tasks.WorkerFunc
	switch action := r.PathValue("action"); action {
	case "start":
		if c.Template {
			return nil, api.BadRequest("CT %d is a template", vmid)
		}
		typ = "vzstart"
		fn = func(ctx context.Context, log tasks.Logger) error { return m.doStart(ctx, vmid, log) }
	case "stop":
		typ = "vzstop"
		fn = func(ctx context.Context, log tasks.Logger) error {
			err := m.lxc.stop(ctx, vmid)
			m.publish("guest.status", vmid, nil)
			return err
		}
	case "shutdown":
		typ = "vzshutdown"
		fn = func(ctx context.Context, log tasks.Logger) error {
			log.Printf("shutting down CT %d (timeout %s, force_stop %t)", vmid, timeout, req.ForceStop)
			err := m.lxc.shutdown(ctx, vmid, timeout, req.ForceStop)
			m.publish("guest.status", vmid, nil)
			return err
		}
	case "reboot":
		typ = "vzreboot"
		fn = func(ctx context.Context, log tasks.Logger) error {
			// Stop + start (not lxc-stop -r) so pending changes and the
			// regenerated config take effect.
			if err := m.lxc.shutdown(ctx, vmid, timeout, true); err != nil {
				return err
			}
			return m.doStart(ctx, vmid, log)
		}
	case "suspend":
		typ = "vzsuspend"
		fn = func(ctx context.Context, log tasks.Logger) error {
			err := m.lxc.freeze(ctx, vmid)
			m.publish("guest.status", vmid, nil)
			return err
		}
	case "resume":
		typ = "vzresume"
		fn = func(ctx context.Context, log tasks.Logger) error {
			err := m.lxc.unfreeze(ctx, vmid)
			m.publish("guest.status", vmid, nil)
			return err
		}
	default:
		return nil, api.NotFound("unknown action %q", action)
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: typ, User: r.Principal.ID(), VMID: vmid}, fn)
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

// doStart applies pending changes, regenerates the lxc config, runs the
// in-rootfs setup and starts the unit.
func (m *Module) doStart(ctx context.Context, vmid api.VMID, log tasks.Logger) error {
	c, _, err := m.loadCT(ctx, vmid)
	if err != nil {
		return err
	}
	if err := checkPowerLock(c); err != nil {
		return err
	}
	if c.Template {
		return api.BadRequest("CT %d is a template", vmid)
	}
	in, err := m.lxc.info(ctx, vmid)
	if err != nil {
		return err
	}
	if in.State != "STOPPED" {
		log.Printf("CT %d is already %s", vmid, strings.ToLower(in.State))
		return nil
	}
	if p, _, err := m.loadPending(ctx, vmid); err != nil {
		return err
	} else if p != nil {
		log.Printf("applying pending changes")
		c, err = m.updateCT(ctx, vmid, func(cur *api.CTConfig) error {
			lock := cur.Lock
			*cur = *p
			cur.Lock = lock
			cur.VMID, cur.Node = vmid, m.node
			return nil
		})
		if err != nil {
			return err
		}
		_ = m.deps.Store.Delete(ctx, store.KeyCTPending(int(vmid)), store.AnyRevision)
	}
	if err := m.prepare(ctx, c, setupOptions{}, log); err != nil {
		return err
	}
	log.Printf("starting %s", UnitName(vmid))
	err = m.lxc.start(ctx, vmid)
	m.publish("guest.status", vmid, nil)
	return err
}

func (m *Module) unlock(r *server.Request) (any, error) {
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	_, err = m.updateCT(r.Context(), vmid, func(c *api.CTConfig) error {
		c.Lock = ""
		return nil
	})
	return nil, err
}

// ---------------------------------------------------------------- delete

func (m *Module) deleteCT(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	q := r.HTTP.URL.Query()
	force := q.Get("force") == "1" || q.Get("force") == "true"
	c, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	if c.Protection {
		return nil, api.Conflict("CT %d is protected", vmid)
	}
	if c.Lock != "" {
		return nil, api.Locked("CT %d is locked (%s)", vmid, c.Lock)
	}
	if st := m.status(r.Context(), c); st.Status != api.StatusStopped && !force {
		return nil, api.Conflict("CT %d is %s; stop it first or use force=1", vmid, st.Status)
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vzdestroy", User: r.Principal.ID(), VMID: vmid, Lock: lockDestroy},
		func(ctx context.Context, log tasks.Logger) error { return m.destroy(ctx, vmid, log) })
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

// destroy stops the CT if needed and removes volumes, snapshots, config,
// the lxc directory and the VMID reservation.
func (m *Module) destroy(ctx context.Context, vmid api.VMID, log tasks.Logger) error {
	c, _, err := m.loadCT(ctx, vmid)
	if err != nil {
		return err
	}
	if in, err := m.lxc.info(ctx, vmid); err == nil && in.State != "STOPPED" {
		log.Printf("stopping CT %d", vmid)
		if err := m.lxc.stop(ctx, vmid); err != nil {
			return err
		}
	}
	snaps, _ := m.deps.Store.List(ctx, fmt.Sprintf("/guests/lxc/%d/snapshots/", vmid))
	vols := ownedVolumes(c)
	if p, _, _ := m.loadPending(ctx, vmid); p != nil {
		for _, v := range ownedVolumes(*p) {
			if !contains(vols, v) {
				vols = append(vols, v)
			}
		}
	}
	for _, s := range snaps {
		name := s.Key[strings.LastIndexByte(s.Key, '/')+1:]
		for _, v := range vols {
			if err := m.Storage.SnapshotDelete(ctx, v, name); err != nil && !api.IsCode(err, api.CodeNotFound) {
				log.Printf("warning: delete snapshot %s of %s: %v", name, v, err)
			}
		}
	}
	for _, v := range vols {
		log.Printf("freeing %s", v)
		if err := m.Storage.Free(ctx, v); err != nil && !api.IsCode(err, api.CodeNotFound) {
			return fmt.Errorf("free %s: %w", v, err)
		}
	}
	if err := os.RemoveAll(filepath.Join(m.lxc.Path, vmid.String())); err != nil {
		return err
	}
	ops := []store.Op{{Key: store.KeyCT(int(vmid)), ExpectRev: store.AnyRevision}}
	for _, s := range snaps {
		ops = append(ops, store.Op{Key: s.Key, ExpectRev: store.AnyRevision})
	}
	if _, err := m.deps.Store.Get(ctx, store.KeyCTPending(int(vmid))); err == nil {
		ops = append(ops, store.Op{Key: store.KeyCTPending(int(vmid)), ExpectRev: store.AnyRevision})
	}
	if _, err := m.deps.Store.Txn(ctx, ops); err != nil {
		return err
	}
	m.releaseVMID(ctx, vmid)
	m.publish("guest.config", vmid, nil)
	log.Printf("CT %d destroyed", vmid)
	return nil
}

// ownedVolumes lists the storage volumes of a config (rootfs and storage
// mount points; bind mounts are not owned).
func ownedVolumes(c api.CTConfig) []string {
	var out []string
	if c.RootFS.Volume != "" {
		out = append(out, c.RootFS.Volume)
	}
	for _, slot := range sortedSlots(c.MountPoints) {
		v := c.MountPoints[slot].Volume
		if v != "" && !strings.HasPrefix(v, "/") {
			out = append(out, v)
		}
	}
	return out
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
