// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package ct

// Backup/restore helpers for WP-backup (additive methods on *Driver, not on
// container.Driver; internal/backup type-asserts them).
//
// Volume tarballs hold container ids, not host ids: for an unprivileged
// CT tar runs as root of a user namespace with the CT's id mapping (the
// same mechanism as template extraction), so an archive restores into any
// mapping.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// Config returns the stored config of a container.
func (d *Driver) Config(ctx context.Context, vmid api.VMID) (api.CTConfig, error) {
	if err := d.m.ready(); err != nil {
		return api.CTConfig{}, err
	}
	c, _, err := d.m.loadCT(ctx, vmid)
	return c, err
}

// VolumeTar is one archived volume.
type VolumeTar struct {
	Slot   string // rootfs, mp0, ...
	Volume string // volid
	Size   int64  // configured size in bytes (0 = unlimited)
	Path   string // the written tarball
}

// ArchiveVolumes writes one tarball per storage volume of the container
// (rootfs and volume mount points; bind mounts are skipped) into dir. The
// caller decides about consistency (frozen or stopped container). Device
// nodes under /dev are not archived (lxc populates /dev at start).
func (d *Driver) ArchiveVolumes(ctx context.Context, vmid api.VMID, dir string, log tasks.Logger) ([]VolumeTar, error) {
	if err := d.m.ready(); err != nil {
		return nil, err
	}
	m := d.m
	c, _, err := m.loadCT(ctx, vmid)
	if err != nil {
		return nil, err
	}
	var im *idMap
	if c.Unprivileged {
		x, err := m.subids.Ensure()
		if err != nil {
			return nil, fmt.Errorf("subuid/subgid: %w", err)
		}
		im = &x
	}
	in, _ := m.lxc.info(ctx, vmid)
	running := in.State != "STOPPED" && in.PID > 0
	type vol struct {
		slot, volid, mp string
		size            int64
	}
	vols := []vol{{"rootfs", c.RootFS.Volume, "/", c.RootFS.SizeB}}
	for _, slot := range sortedSlots(c.MountPoints) {
		mp := c.MountPoints[slot]
		if mp.Volume == "" || strings.HasPrefix(mp.Volume, "/") {
			continue
		}
		vols = append(vols, vol{slot, mp.Volume, mp.Path, mp.SizeB})
	}
	var out []VolumeTar
	for _, v := range vols {
		spec, err := m.resolveVolume(ctx, v.volid)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", v.slot, err)
		}
		dst := filepath.Join(dir, v.slot+".tar")
		tarIt := func(src string) error {
			log.Printf("%s: archiving %s", v.slot, v.volid)
			return m.tarVolume(ctx, src, dst, v.slot == "rootfs", im)
		}
		switch {
		case spec.Kind == kindDir:
			err = tarIt(spec.Path)
		case running:
			// The running CT has the volume mounted: read it through the
			// container's mount namespace instead of mounting it twice.
			err = tarIt(filepath.Join(fmt.Sprintf("/proc/%d/root", in.PID), v.mp))
		default:
			err = m.withRootfs(ctx, spec, tarIt)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", v.slot, err)
		}
		out = append(out, VolumeTar{Slot: v.slot, Volume: v.volid, Size: v.size, Path: dst})
	}
	return out, nil
}

// tarVolume writes a tarball of src to dst (in the CT's user namespace for
// unprivileged containers).
func (m *Module) tarVolume(ctx context.Context, src, dst string, rootfs bool, im *idMap) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	args := []string{"-cpf", "-", "--numeric-owner", "--xattrs", "--xattrs-include=user.*",
		"--xattrs-include=security.capability", "--one-file-system", "--sparse", "-C", src}
	if rootfs {
		args = append(args, "--exclude=./dev/*")
	}
	args = append(args, ".")
	var errb strings.Builder
	if im == nil {
		err = m.lxc.Run.Run(ctx, nil, f, &errb, "tar", args...)
	} else {
		ur, ok := m.lxc.Run.(UsernsRunner)
		if !ok {
			return fmt.Errorf("runner can't run commands in a user namespace")
		}
		// The namespace's root may not reach src through its parents: hand
		// it the open directory.
		d, derr := os.Open(src)
		if derr != nil {
			return derr
		}
		defer d.Close()
		for i, a := range args {
			if a == "-C" {
				args[i+1] = usernsFD(0)
				break
			}
		}
		err = ur.RunUserns(ctx, *im, UsernsIO{Stdout: f, Stderr: &errb, Files: []*os.File{d}}, "tar", args...)
	}
	if err != nil {
		return fmt.Errorf("tar: %w: %s", err, lastLines(strings.TrimSpace(errb.String()), 5))
	}
	return f.Close()
}

// Restore creates a container from a backup: spec carries the archived
// config with RootFS/MountPoints volumes rewritten to "<storage>:<GiB>"
// (bind mounts are kept as they are); tars maps a slot to its tarball.
// spec.VMID must be free (the caller destroys an existing CT first when
// overwriting).
func (d *Driver) Restore(ctx context.Context, spec api.CTConfig, tars map[string]string, log tasks.Logger) (err error) {
	if err := d.m.ready(); err != nil {
		return err
	}
	if err := d.m.needStorage(); err != nil {
		return err
	}
	m := d.m
	spec.Lock, spec.Digest, spec.Template, spec.ManagedBy, spec.OSTemplate = "", "", false, "", ""
	newVols := map[string]string{}
	st, size, ok := parseNewVolume(spec.RootFS.Volume)
	if !ok {
		return api.BadRequest("rootfs.volume: %q is not \"<storage>:<GiB>\"", spec.RootFS.Volume)
	}
	newVols["rootfs"], spec.RootFS.SizeB, spec.RootFS.Path = st, size, "/"
	for slot, mp := range spec.MountPoints {
		if strings.HasPrefix(mp.Volume, "/") {
			continue
		}
		st, size, ok := parseNewVolume(mp.Volume)
		if !ok {
			return api.BadRequest("mountpoints.%s.volume: %q is not \"<storage>:<GiB>\"", slot, mp.Volume)
		}
		newVols[slot] = st
		mp.SizeB = size
		spec.MountPoints[slot] = mp
	}
	if err := normalize(&spec); err != nil {
		return err
	}
	for _, n := range spec.Nets {
		if _, err := m.resolveBridge(ctx, n.Network); err != nil {
			return err
		}
	}
	vmid, err := m.allocVMID(ctx, spec.VMID, spec.Hostname)
	if err != nil {
		return err
	}
	spec.VMID, spec.Node, spec.Lock = vmid, m.node, api.LockCreate
	placeholder := spec
	placeholder.RootFS.Volume = ""
	placeholder.MountPoints = map[string]api.MountPoint{}
	for slot, mp := range spec.MountPoints {
		if strings.HasPrefix(mp.Volume, "/") {
			placeholder.MountPoints[slot] = mp
		}
	}
	if _, err := m.saveCT(ctx, placeholder, store.MustNotExist); err != nil {
		m.releaseVMID(ctx, vmid)
		if api.IsCode(err, api.CodeConflict) {
			return api.Conflict("CT %d already exists", vmid)
		}
		return err
	}
	var allocated []string
	defer func() {
		if err != nil {
			m.abortCreate(context.WithoutCancel(ctx), vmid, allocated, log)
		}
	}()
	var im *idMap
	uid, gid := 0, 0
	if spec.Unprivileged {
		x, err := m.subids.Ensure()
		if err != nil {
			return fmt.Errorf("subuid/subgid: %w", err)
		}
		im = &x
		uid, gid = x.UIDBase, x.GIDBase
	}
	slots := append([]string{"rootfs"}, sortedSlots(spec.MountPoints)...)
	for _, slot := range slots {
		storageID, ok := newVols[slot]
		if !ok {
			continue // bind mount
		}
		size := spec.RootFS.SizeB
		if slot != "rootfs" {
			size = spec.MountPoints[slot].SizeB
		}
		volid, vs, err := m.allocVolume(ctx, vmid, storageID, size, uid, gid, log)
		if err != nil {
			return fmt.Errorf("%s: %w", slot, err)
		}
		allocated = append(allocated, volid)
		if slot == "rootfs" {
			spec.RootFS.Volume = volid
		} else {
			mp := spec.MountPoints[slot]
			mp.Volume = volid
			spec.MountPoints[slot] = mp
		}
		if tar := tars[slot]; tar != "" {
			log.Printf("%s: extracting into %s", slot, volid)
			if im != nil {
				// tar runs as the container's root: hand it the tarball
				// (the caller keeps the directories traversable, 0711).
				if err := os.Chown(tar, uid, gid); err != nil {
					return fmt.Errorf("%s: %w", slot, err)
				}
			}
			if err := m.withRootfs(ctx, vs, func(dir string) error { return m.extractTemplate(ctx, tar, dir, im) }); err != nil {
				return fmt.Errorf("%s: %w", slot, err)
			}
		} else {
			log.Printf("%s: no data in the archive; left empty", slot)
		}
	}
	if _, err := m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
		lock := c.Lock
		*c = spec
		c.Lock = lock
		return nil
	}); err != nil {
		return err
	}
	if err := m.prepare(ctx, spec, setupOptions{}, log); err != nil {
		return err
	}
	if _, err := m.updateCT(ctx, vmid, func(c *api.CTConfig) error {
		if c.Lock == api.LockCreate {
			c.Lock = ""
		}
		return nil
	}); err != nil {
		return err
	}
	log.Printf("CT %d restored", vmid)
	return nil
}

// Destroy removes a stopped container with its volumes (restore with force).
func (d *Driver) Destroy(ctx context.Context, vmid api.VMID, log tasks.Logger) error {
	if err := d.m.ready(); err != nil {
		return err
	}
	c, _, err := d.m.loadCT(ctx, vmid)
	if err != nil {
		return err
	}
	if c.Protection {
		return api.Conflict("CT %d is protected", vmid)
	}
	if st := d.m.status(ctx, c); st.Status != api.StatusStopped {
		return api.Conflict("CT %d is running; stop it first", vmid)
	}
	return d.m.destroy(ctx, vmid, log)
}
