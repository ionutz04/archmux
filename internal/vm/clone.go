// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// ---------------------------------------------------------------- clone

type cloneReq struct {
	NewID       api.VMID `json:"newid"`
	Name        string   `json:"name,omitempty"`
	Full        *bool    `json:"full,omitempty"`
	Storage     string   `json:"storage,omitempty"`
	Target      string   `json:"target,omitempty"`
	Description string   `json:"description,omitempty"`
}

func (m *Module) hClone(r *server.Request) (any, error) {
	src, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	var req cloneReq
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	if req.NewID < api.MinVMID {
		return nil, api.BadRequest("newid is required")
	}
	if req.Target != "" && req.Target != m.deps.Node {
		return nil, api.NotSupported("cross-node clones are not implemented")
	}
	if err := r.Check("/vms", auth.VMAllocate); err != nil {
		return nil, err
	}
	full := req.Full == nil || *req.Full
	if !full && !src.Template {
		return nil, api.BadRequest("linked clones need a template as source")
	}
	if m.Storage == nil {
		for _, d := range src.Disks {
			if d.Media != "cdrom" {
				return nil, api.Unavailable("storage manager not available: cannot clone disks")
			}
		}
	}
	if !src.Template {
		if err := m.requireStopped(r.Context(), src, "clone it"); err != nil {
			return nil, err
		}
	}
	for _, d := range src.Disks {
		st := req.Storage
		if st == "" {
			if v, err := api.ParseVolID(d.Volume); err == nil {
				st = v.Storage
			}
		}
		if st != "" && st != api.PathStorage {
			if err := r.Check("/storage/"+st, auth.DatastoreAllocateSpace); err != nil {
				return nil, err
			}
		}
	}
	ctx := r.Context()
	name := req.Name
	if name == "" {
		name = "vm" + req.NewID.String()
	}
	newid, err := m.allocVMID(ctx, req.NewID, name)
	if err != nil {
		return nil, err
	}
	dst := *src
	dst.VMID, dst.Name, dst.Node = newid, name, m.deps.Node
	dst.Description = req.Description
	dst.Template, dst.Protection, dst.Lock = false, false, api.LockCreate
	dst.Libvirt = api.LibvirtBinding{DomainName: m.deps.Config.Libvirt.DomainPrefix + newid.String(), UUID: randomUUID()}
	dst.Disks, dst.Nets = cloneDisks(src.Disks), cloneNets(src.Nets)
	for slot, n := range dst.Nets {
		n.MAC = randomMAC()
		dst.Nets[slot] = n
	}
	if _, err := m.saveConfig(ctx, &dst, 0); err != nil {
		_ = m.releaseVMID(ctx, newid)
		return nil, err
	}
	return m.startTask(r, "qmclone", src.VMID, api.LockClone, func(ctx context.Context, log tasks.Logger) error {
		if err := m.clone(ctx, src, &dst, full, req.Storage, log); err != nil {
			log.Printf("clone failed: %v; cleaning up", err)
			m.undoCreate(context.Background(), &dst)
			return err
		}
		return nil
	})
}

// dropCloudInitSeeds removes the source's cloud-init seed from the clone's
// disks: the clone gets its own seed (ensureCloudInit picks the slot).
// Keeping the slot as an empty CD-ROM made it a second, stray drive on
// every clone generation (found live on a linked clone).
func dropCloudInitSeeds(disks map[string]api.DiskConfig) {
	for slot, d := range disks {
		if d.Media == "cdrom" && strings.Contains(d.Volume, "-cloudinit.") {
			delete(disks, slot)
		}
	}
}

func (m *Module) clone(ctx context.Context, src, dst *api.VMConfig, full bool, targetStorage string, log tasks.Logger) error {
	dropCloudInitSeeds(dst.Disks)
	for _, slot := range SortedDiskSlots(src.Disks) {
		d := src.Disks[slot]
		if d.Media == "cdrom" {
			continue
		}
		if strings.HasPrefix(d.Volume, api.PathStorage+":") {
			return api.NotSupported("disk %s is outside every storage; move it first", d.Volume)
		}
		volid, err := m.Storage.Clone(ctx, d.Volume, dst.VMID, !full, targetStorage)
		if err != nil {
			return fmt.Errorf("%s: %w", slot, err)
		}
		log.Printf("%s: %s -> %s", slot, d.Volume, volid)
		d.Volume = volid
		dst.Disks[slot] = d
	}
	if src.EFIDisk != nil && !strings.HasPrefix(src.EFIDisk.Volume, api.PathStorage+":") {
		volid, err := m.Storage.Clone(ctx, src.EFIDisk.Volume, dst.VMID, false, targetStorage)
		if err != nil {
			return fmt.Errorf("efidisk: %w", err)
		}
		e := *src.EFIDisk
		e.Volume = volid
		dst.EFIDisk = &e
	}
	if dst.CloudInit != nil && m.Storage != nil {
		if _, err := m.ensureCloudInit(ctx, dst, true); err != nil {
			return fmt.Errorf("cloud-init: %w", err)
		}
	}
	if _, err := m.define(ctx, dst); err != nil {
		return err
	}
	dst.Lock = ""
	if _, err := m.saveConfig(ctx, dst, store.AnyRevision); err != nil {
		return err
	}
	log.Printf("VM %d cloned to %d (%s)", src.VMID, dst.VMID, dst.Name)
	m.publish(EventGuestConfig, dst.VMID, dst)
	return nil
}

// ---------------------------------------------------------------- template

func (m *Module) hTemplate(r *server.Request) (any, error) {
	cfg, rev, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	if cfg.Template {
		return nil, api.Conflict("VM %d is already a template", cfg.VMID)
	}
	if err := m.requireStopped(r.Context(), cfg, "convert it to a template"); err != nil {
		return nil, err
	}
	return m.startTask(r, "qmtemplate", cfg.VMID, api.LockDisk, func(ctx context.Context, log tasks.Logger) error {
		cfg, rev, err = m.loadConfig(ctx, cfg.VMID)
		if err != nil {
			return err
		}
		cfg.Template = true
		if _, err := m.define(ctx, cfg); err != nil {
			return err
		}
		if _, err := m.saveConfig(ctx, cfg, rev); err != nil {
			return err
		}
		log.Printf("VM %d is now a template", cfg.VMID)
		m.publish(EventGuestConfig, cfg.VMID, cfg)
		return nil
	})
}

// ---------------------------------------------------------------- resize

type resizeReq struct {
	Disk string `json:"disk"`
	Size string `json:"size"`
}

// parseSize parses "+10G", "64G", "512M" into bytes (delta reports +).
func parseSize(s string) (n int64, delta bool, err error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "+") {
		delta = true
		s = s[1:]
	}
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "T"):
		mult, s = 1<<40, s[:len(s)-1]
	case strings.HasSuffix(s, "G"):
		mult, s = 1<<30, s[:len(s)-1]
	case strings.HasSuffix(s, "M"):
		mult, s = 1<<20, s[:len(s)-1]
	case strings.HasSuffix(s, "K"):
		mult, s = 1<<10, s[:len(s)-1]
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0, false, api.BadRequest("invalid size %q", s)
	}
	return v * mult, delta, nil
}

func (m *Module) hResize(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	var req resizeReq
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	d, ok := cfg.Disks[req.Disk]
	if !ok || d.Media == "cdrom" {
		return nil, api.NotFound("disk %s not found", req.Disk)
	}
	if strings.HasPrefix(d.Volume, api.PathStorage+":") {
		return nil, api.NotSupported("disk %s is outside every storage; resize is disabled", d.Volume)
	}
	if m.Storage == nil {
		return nil, api.Unavailable("storage manager not available")
	}
	size, delta, err := parseSize(req.Size)
	if err != nil {
		return nil, err
	}
	return m.startTask(r, "qmresize", cfg.VMID, api.LockDisk, func(ctx context.Context, log tasks.Logger) error {
		cfg, rev, err := m.loadConfig(ctx, cfg.VMID)
		if err != nil {
			return err
		}
		d := cfg.Disks[req.Disk]
		cur, err := m.Storage.Size(ctx, d.Volume)
		if err != nil {
			return err
		}
		want := size
		if delta {
			want = cur + size
		}
		if want <= cur {
			return api.BadRequest("new size %d is not larger than the current %d bytes (shrinking is refused)", want, cur)
		}
		st, err := m.domainState(ctx, cfg)
		if err != nil {
			return err
		}
		if isActive(st) {
			l, dom, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
			if err != nil {
				return err
			}
			dev, _, _ := SlotTarget(req.Disk)
			if err := l.DomainBlockResize(dom, dev, uint64(want), libvirt.DomainBlockResizeBytes); err != nil {
				return lvErr(err)
			}
		} else if err := m.Storage.Resize(ctx, d.Volume, want); err != nil {
			return err
		}
		d.SizeB = want
		cfg.Disks[req.Disk] = d
		if _, err := m.saveConfig(ctx, cfg, rev); err != nil {
			return err
		}
		log.Printf("%s resized to %d MiB", req.Disk, want>>20)
		return nil
	})
}

// ---------------------------------------------------------------- move_disk

type moveReq struct {
	Disk    string `json:"disk"`
	Storage string `json:"storage"`
	Format  string `json:"format,omitempty"`
	Delete  bool   `json:"delete,omitempty"`
}

func (m *Module) hMoveDisk(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	var req moveReq
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	d, ok := cfg.Disks[req.Disk]
	if !ok || d.Media == "cdrom" {
		return nil, api.NotFound("disk %s not found", req.Disk)
	}
	if req.Storage == "" || !api.StorageIDRe.MatchString(req.Storage) {
		return nil, api.BadRequest("storage is required")
	}
	if m.Storage == nil {
		return nil, api.Unavailable("storage manager not available")
	}
	if err := r.Check("/storage/"+req.Storage, auth.DatastoreAllocateSpace); err != nil {
		return nil, err
	}
	return m.startTask(r, "qmmove", cfg.VMID, api.LockDisk, func(ctx context.Context, log tasks.Logger) error {
		return m.moveDisk(ctx, cfg.VMID, req, log)
	})
}

func (m *Module) moveDisk(ctx context.Context, vmid api.VMID, req moveReq, log tasks.Logger) error {
	cfg, rev, err := m.loadConfig(ctx, vmid)
	if err != nil {
		return err
	}
	d := cfg.Disks[req.Disk]
	st, err := m.domainState(ctx, cfg)
	if err != nil {
		return err
	}
	old := d.Volume
	var newVol string
	if !isActive(st) {
		newVol, err = m.Storage.Clone(ctx, d.Volume, vmid, false, req.Storage)
		if err != nil {
			return err
		}
		log.Printf("%s copied to %s", old, newVol)
	} else {
		// live: allocate the target, blockcopy, pivot (docs: libvirt blockcopy)
		size, err := m.Storage.Size(ctx, d.Volume)
		if err != nil {
			return err
		}
		format := req.Format
		if format == "" {
			format = d.Format
		}
		if format == "" {
			format = "qcow2"
		}
		newVol, err = m.Storage.Alloc(ctx, req.Storage, vmid, "", size, format)
		if err != nil {
			return err
		}
		path, pformat, err := m.Storage.Path(ctx, newVol)
		if err != nil {
			return err
		}
		if pformat != "" {
			format = pformat
		}
		l, dom, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
		if err != nil {
			return err
		}
		dev, _, _ := SlotTarget(req.Disk)
		dest := El("disk", "type", "file", "device", "disk").Add(El("driver", "name", "qemu", "type", format), El("source", "file", path))
		if strings.HasPrefix(path, "/dev/") {
			dest = El("disk", "type", "block", "device", "disk").Add(El("driver", "name", "qemu", "type", format), El("source", "dev", path))
		}
		flags := libvirt.DomainBlockCopyReuseExt | libvirt.DomainBlockCopyTransientJob
		if err := l.DomainBlockCopy(dom, dev, dest.String(), nil, flags); err != nil {
			_ = m.Storage.Free(ctx, newVol)
			return lvErr(err)
		}
		log.Printf("block copy %s -> %s started", old, newVol)
		for {
			found, _, _, cur, end, err := l.DomainGetBlockJobInfo(dom, dev, uint32(libvirt.DomainBlockJobInfoBandwidthBytes))
			if err != nil {
				return lvErr(err)
			}
			if found == 0 {
				return api.Errorf(500, api.CodeInternal, "block job vanished")
			}
			if end > 0 {
				log.Progress(float64(cur) / float64(end))
			}
			if end > 0 && cur >= end {
				break
			}
			if !sleepCtx(ctx, time.Second) {
				_ = l.DomainBlockJobAbort(dom, dev, 0)
				_ = m.Storage.Free(ctx, newVol)
				return ctx.Err()
			}
		}
		if err := l.DomainBlockJobAbort(dom, dev, libvirt.DomainBlockJobAbortPivot); err != nil {
			_ = m.Storage.Free(ctx, newVol)
			return lvErr(err)
		}
		log.Printf("pivoted to %s", newVol)
		d.Format = format
	}
	d.Volume = newVol
	cfg.Disks[req.Disk] = d
	if _, err := m.define(ctx, cfg); err != nil {
		return err
	}
	if _, err := m.saveConfig(ctx, cfg, rev); err != nil {
		return err
	}
	if req.Delete && !strings.HasPrefix(old, api.PathStorage+":") {
		if err := m.Storage.Free(ctx, old); err != nil {
			log.Printf("warning: could not free %s: %v", old, err)
		} else {
			log.Printf("%s deleted", old)
		}
	} else if !strings.HasPrefix(old, api.PathStorage+":") {
		slot := nextFreeSlot(cfg.Disks, "unused")
		cfg.Disks[slot] = api.DiskConfig{Volume: old}
		_, _ = m.saveConfig(ctx, cfg, store.AnyRevision)
		log.Printf("%s kept as %s", old, slot)
	}
	m.publish(EventGuestConfig, cfg.VMID, cfg)
	return nil
}
