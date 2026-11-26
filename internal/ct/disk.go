// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// parseSize parses "64G", "+10G", "512M", "1T" or plain bytes.
func parseSize(s string) (n int64, delta bool, err error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "+") {
		delta = true
		s = s[1:]
	}
	mult := int64(1)
	if s != "" {
		switch s[len(s)-1] {
		case 'K', 'k':
			mult = 1 << 10
		case 'M', 'm':
			mult = 1 << 20
		case 'G', 'g':
			mult = 1 << 30
		case 'T', 't':
			mult = 1 << 40
		}
		if mult != 1 {
			s = s[:len(s)-1]
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, false, api.BadRequest("invalid size %q", s)
	}
	return int64(f * float64(mult)), delta, nil
}

// volumeSlot returns the mount point for "rootfs" or "mpN".
func volumeSlot(c api.CTConfig, slot string) (api.MountPoint, error) {
	if slot == "rootfs" {
		return c.RootFS, nil
	}
	mp, ok := c.MountPoints[slot]
	if !ok {
		return mp, api.BadRequest("no volume %q (want rootfs or mpN)", slot)
	}
	if strings.HasPrefix(mp.Volume, "/") {
		return mp, api.BadRequest("%s is a bind mount", slot)
	}
	return mp, nil
}

func setVolumeSlot(c *api.CTConfig, slot string, mp api.MountPoint) {
	if slot == "rootfs" {
		c.RootFS = mp
		return
	}
	c.MountPoints[slot] = mp
}

type resizeRequest struct {
	Disk string `json:"disk"`
	Size string `json:"size"`
}

func (m *Module) resize(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	var req resizeRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	n, delta, err := parseSize(req.Size)
	if err != nil {
		return nil, err
	}
	c, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	mp, err := volumeSlot(c, req.Disk)
	if err != nil {
		return nil, err
	}
	cur := mp.SizeB
	if s, err := m.Storage.Size(r.Context(), mp.Volume); err == nil && s > 0 {
		cur = s
	}
	target := n
	if delta {
		target = cur + n
	}
	if target < cur {
		return nil, api.BadRequest("shrinking is not supported (%d < %d)", target, cur)
	}
	if vid, err := api.ParseVolID(mp.Volume); err == nil {
		if err := r.Check("/storage/"+vid.Storage, auth.DatastoreAllocateSpace); err != nil {
			return nil, err
		}
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vzresize", User: r.Principal.ID(), VMID: vmid, Lock: api.LockDisk},
		func(ctx context.Context, log tasks.Logger) error {
			log.Printf("resize %s (%s) to %s", req.Disk, mp.Volume, humanBytes(target))
			if err := m.Storage.Resize(ctx, mp.Volume, target); err != nil {
				return err
			}
			v, err := m.resolveVolume(ctx, mp.Volume)
			if err != nil {
				return err
			}
			if v.Kind != kindDir {
				if err := m.growFS(ctx, vmid, v, log); err != nil {
					return err
				}
			}
			_, err = m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
				x, err := volumeSlot(*c, req.Disk)
				if err != nil {
					return err
				}
				x.SizeB = target
				setVolumeSlot(c, req.Disk, x)
				return nil
			})
			return err
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}

// growFS grows ext4 on an image or block volume (online while running:
// resize2fs supports growing a mounted ext4).
func (m *Module) growFS(ctx context.Context, vmid api.VMID, v volSpec, log tasks.Logger) error {
	dev := v.Path
	if v.Kind == kindLoop {
		// The kernel loop device backing a running CT must see the new size.
		out, err := output(ctx, m.lxc.Run, "losetup", "-j", v.Path, "-O", "NAME", "-n")
		if err == nil && strings.TrimSpace(out) != "" {
			dev = strings.Fields(out)[0]
			if err := run(ctx, m.lxc.Run, "losetup", "-c", dev); err != nil {
				return err
			}
		} else {
			if err := run(ctx, m.lxc.Run, "e2fsck", "-f", "-p", v.Path); err != nil {
				log.Printf("warning: e2fsck: %v", err)
			}
		}
	}
	log.Printf("resize2fs %s", dev)
	return run(ctx, m.lxc.Run, "resize2fs", dev)
}

type moveRequest struct {
	Volume  string `json:"volume"`
	Storage string `json:"storage"`
	Delete  bool   `json:"delete,omitempty"`
}

func (m *Module) moveVolume(r *server.Request) (any, error) {
	if err := m.needStorage(); err != nil {
		return nil, err
	}
	vmid, err := r.VMID()
	if err != nil {
		return nil, err
	}
	var req moveRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	c, _, err := m.loadCT(r.Context(), vmid)
	if err != nil {
		return nil, err
	}
	mp, err := volumeSlot(c, req.Volume)
	if err != nil {
		return nil, err
	}
	if st := m.status(r.Context(), c); st.Status != api.StatusStopped {
		return nil, api.Conflict("CT %d must be stopped to move a volume", vmid)
	}
	if req.Delete && len(m.snapshotNames(r.Context(), vmid)) > 0 {
		return nil, api.Conflict("CT %d has snapshots; the source volume can't be deleted", vmid)
	}
	if err := r.Check("/storage/"+req.Storage, auth.DatastoreAllocateSpace); err != nil {
		return nil, err
	}
	sc, err := m.Storage.Get(r.Context(), req.Storage)
	if err != nil {
		return nil, err
	}
	if !hasContent(sc.Content, api.ContentRootdir) {
		return nil, api.BadRequest("storage %s does not allow content rootdir", req.Storage)
	}
	upid, err := m.deps.Tasks.Start(r.Context(), tasks.Spec{Type: "vzmove", User: r.Principal.ID(), VMID: vmid, Lock: api.LockDisk},
		func(ctx context.Context, log tasks.Logger) error {
			log.Printf("copying %s to storage %s", mp.Volume, req.Storage)
			nv, err := m.Storage.Clone(ctx, mp.Volume, vmid, false, req.Storage)
			if err != nil {
				return err
			}
			if _, err := m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
				x, err := volumeSlot(*c, req.Volume)
				if err != nil {
					return err
				}
				x.Volume = nv
				setVolumeSlot(c, req.Volume, x)
				return nil
			}); err != nil {
				_ = m.Storage.Free(context.WithoutCancel(ctx), nv)
				return err
			}
			log.Printf("%s is now %s", req.Volume, nv)
			if req.Delete {
				log.Printf("freeing %s", mp.Volume)
				if err := m.Storage.Free(ctx, mp.Volume); err != nil {
					return fmt.Errorf("free old volume: %w", err)
				}
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return api.TaskRef{UPID: upid}, nil
}
