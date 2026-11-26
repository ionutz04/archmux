// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// restorePlan is a validated restore.
type restorePlan struct {
	req       api.RestoreRequest
	path      string // archive file
	man       *api.BackupManifest
	overwrite *guestRef
	// storages maps each source storage of the archive to its target.
	storages map[string]string
}

// targetStorage returns where a volume of source storage src goes.
func (p *restorePlan) targetStorage(src string) string {
	if t := p.storages[src]; t != "" {
		return t
	}
	return src
}

func (m *Module) hRestore(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	var req api.RestoreRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	p, err := m.planRestore(r.Context(), req, func(path string, privs ...auth.Priv) error { return r.Check(path, privs...) })
	if err != nil {
		return nil, err
	}
	return m.startRestore(r.Context(), r.Principal.ID(), p)
}

// planRestore validates a restore request; check is the caller's RBAC
// check (nil = allow all, the CLI as root and tests).
func (m *Module) planRestore(ctx context.Context, req api.RestoreRequest, check func(path string, privs ...auth.Priv) error) (*restorePlan, error) {
	if check == nil {
		check = func(string, ...auth.Priv) error { return nil }
	}
	vid, err := api.ParseVolID(req.Archive)
	if err != nil {
		return nil, api.Validation(map[string]string{"archive": err.Error()})
	}
	if req.VMID < api.MinVMID || req.VMID > api.MaxVMID {
		return nil, api.Validation(map[string]string{"vmid": "required, " + fmt.Sprintf("%d..%d", api.MinVMID, api.MaxVMID)})
	}
	if err := check("/storage/"+vid.Storage, auth.DatastoreAudit); err != nil {
		return nil, err
	}
	if err := check("/vms", auth.VMAllocate); err != nil {
		if err2 := check("/vms/"+req.VMID.String(), auth.VMAllocate); err2 != nil {
			return nil, err
		}
	}
	path, _, err := m.Storage.Path(ctx, req.Archive)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, api.NotFound("archive %s not found", req.Archive)
	}
	man, err := ReadManifest(ctx, path)
	if err != nil {
		return nil, err
	}
	p := &restorePlan{req: req, path: path, man: man, storages: map[string]string{}}
	// Target storages: storage_map, else storage, else the original one.
	content := api.ContentImages
	if man.Type == api.GuestLXC {
		content = api.ContentRootdir
	}
	for _, f := range man.Files {
		if f.Volume == "" {
			continue
		}
		src := ""
		if v, err := api.ParseVolID(f.Volume); err == nil && v.Storage != api.PathStorage {
			src = v.Storage
		}
		dst := req.StorageMap[src]
		if dst == "" {
			dst = req.Storage
		}
		if dst == "" {
			dst = src
		}
		if dst == "" {
			return nil, api.Validation(map[string]string{"storage": fmt.Sprintf("%s came from a path outside any storage (%s); choose a target storage", f.Slot, f.Volume)})
		}
		sc, err := m.Storage.Get(ctx, dst)
		if err != nil {
			return nil, api.Validation(map[string]string{"storage": fmt.Sprintf("%s: target storage %s: %v", f.Slot, dst, err)})
		}
		if !contains(sc.Content, content) {
			return nil, api.Validation(map[string]string{"storage": fmt.Sprintf("storage %s does not allow content %s", dst, content)})
		}
		if err := check("/storage/"+dst, auth.DatastoreAllocateSpace); err != nil {
			return nil, err
		}
		p.storages[src] = dst
	}
	if g, ok := m.lookupGuest(ctx, req.VMID); ok {
		if !req.Force {
			return nil, api.Conflict("%s %d exists; set force to overwrite it", kindName(g.Type), req.VMID)
		}
		if g.Type != man.Type {
			return nil, api.Conflict("%d is a %s; an archive of a %s can't overwrite it", req.VMID, kindName(g.Type), kindName(man.Type))
		}
		if g.Node != m.node {
			return nil, api.BadRequest("guest %d is on node %s", req.VMID, g.Node)
		}
		if err := check("/vms/"+req.VMID.String(), auth.VMAllocate); err != nil {
			return nil, err
		}
		if err := m.checkStopped(ctx, g); err != nil {
			return nil, err
		}
		p.overwrite = &g
	} else if _, err := m.deps.Store.Get(ctx, store.KeyVMIDIndex(int(req.VMID))); err == nil {
		return nil, api.Conflict("VMID %d is reserved by another guest", req.VMID)
	}
	return p, nil
}

func (m *Module) checkStopped(ctx context.Context, g guestRef) error {
	var status api.GuestStatus
	switch g.Type {
	case api.GuestQEMU:
		if m.VM == nil {
			return api.Unavailable("VM driver not available")
		}
		st, err := m.VM.Status(ctx, g.VMID)
		if err != nil {
			return err
		}
		status = st.Status
	default:
		if m.CT == nil {
			return api.Unavailable("container driver not available")
		}
		st, err := m.CT.Status(ctx, g.VMID)
		if err != nil {
			return err
		}
		status = st.Status
	}
	if status != api.StatusStopped {
		return api.Conflict("%s %d is %s; stop it before overwriting it", kindName(g.Type), g.VMID, status)
	}
	return nil
}

func (m *Module) startRestore(ctx context.Context, user string, p *restorePlan) (api.TaskRef, error) {
	typ := "qmrestore"
	if p.man.Type == api.GuestLXC {
		typ = "vzrestore"
	}
	upid, err := m.deps.Tasks.Start(ctx, tasks.Spec{Type: typ, User: user, VMID: p.req.VMID}, func(ctx context.Context, log tasks.Logger) error {
		return m.runRestore(ctx, p, log)
	})
	if err != nil {
		return api.TaskRef{}, err
	}
	return api.TaskRef{UPID: upid}, nil
}

func (m *Module) runRestore(ctx context.Context, p *restorePlan, log tasks.Logger) error {
	man := p.man
	log.Printf("restoring %s (%s %d from node %s, %s, mode %s) to %d", filepath.Base(p.path), kindName(man.Type), man.VMID, man.Node, man.Time.Local().Format("2006-01-02 15:04:05"), man.Mode, p.req.VMID)
	stage, err := os.MkdirTemp(filepath.Dir(p.path), ".restore-"+p.req.VMID.String()+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	log.Printf("extracting archive")
	if err := extractArchive(ctx, p.path, stage); err != nil {
		return err
	}
	for _, f := range man.Files {
		if _, err := os.Stat(filepath.Join(stage, f.Name)); err != nil {
			return fmt.Errorf("archive member %s missing: %w", f.Name, err)
		}
	}
	// Unprivileged CT volumes are unpacked by tar running as the CT's root
	// (ct chowns each tarball to it): the directories must be traversable,
	// not listable.
	for _, d := range []string{stage, filepath.Join(stage, "volumes")} {
		if _, err := os.Stat(d); err == nil {
			if err := os.Chmod(d, 0o711); err != nil {
				return err
			}
		}
	}
	if p.overwrite != nil {
		log.Printf("removing existing %s %d (force)", kindName(p.overwrite.Type), p.overwrite.VMID)
		var err error
		if p.overwrite.Type == api.GuestQEMU {
			err = m.vmd.Destroy(ctx, p.overwrite.VMID, log)
		} else {
			err = m.ctd.Destroy(ctx, p.overwrite.VMID, log)
		}
		if err != nil {
			return err
		}
	}
	if man.Type == api.GuestQEMU {
		return m.restoreVM(ctx, p, stage, log)
	}
	return m.restoreCT(ctx, p, stage, log)
}

// deepCopy copies a config through JSON.
func deepCopy[T any](in *T) (*T, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var out T
	return &out, json.Unmarshal(b, &out)
}

func sourceStorage(volid string) string {
	if v, err := api.ParseVolID(volid); err == nil && v.Storage != api.PathStorage {
		return v.Storage
	}
	return ""
}

// rawOnly reports storage types whose images are raw.
func rawOnly(t api.StorageType) bool {
	return t == api.StorageLVMThin || t == api.StorageZFSPool || t == api.StorageBtrfs
}

func (m *Module) restoreVM(ctx context.Context, p *restorePlan, stage string, log tasks.Logger) error {
	if m.vmd == nil {
		return api.Unavailable("VM driver not available")
	}
	cfg, err := deepCopy(p.man.VM)
	if err != nil {
		return err
	}
	cfg.VMID = p.req.VMID
	if p.req.Name != "" {
		cfg.Name = p.req.Name
	} else if cfg.VMID != p.man.VMID && cfg.Name == "vm"+p.man.VMID.String() {
		cfg.Name = "vm" + cfg.VMID.String()
	}
	files := map[string]api.BackupFile{}
	for _, f := range p.man.Files {
		files[f.Slot] = f
	}
	disks := map[string]api.DiskConfig{}
	for slot, d := range cfg.Disks {
		f, ok := files[slot]
		switch {
		case ok:
			st := p.targetStorage(sourceStorage(d.Volume))
			sc, err := m.Storage.Get(ctx, st)
			if err != nil {
				return err
			}
			format := d.Format
			if format != "raw" && format != "qcow2" {
				format = "qcow2"
			}
			if rawOnly(sc.Type) {
				format = "raw"
			}
			mib := (f.Size + (1<<20 - 1)) >> 20
			d.Volume, d.Format, d.SizeB = fmt.Sprintf("%s:%dM", st, mib), format, 0
			disks[slot] = d
		case d.Media == "cdrom" && strings.Contains(d.Volume, "-cloudinit."):
			// regenerated for the new VM
		case d.Media == "cdrom":
			if d.Volume != "none" && d.Volume != "cdrom" {
				if _, _, err := m.Storage.Path(ctx, d.Volume); err != nil {
					log.Printf("%s: %s is not available here; drive left empty", slot, d.Volume)
					d.Volume = "none"
				}
			}
			disks[slot] = d
		default:
			log.Printf("%s: %s was not in the backup; not restored", slot, d.Volume)
		}
	}
	cfg.Disks = disks
	if cfg.EFIDisk != nil {
		st := p.targetStorage(sourceStorage(cfg.EFIDisk.Volume))
		if f, ok := files["efidisk"]; ok {
			st = p.targetStorage(sourceStorage(f.Volume))
		}
		if st == "" {
			st = p.req.Storage
		}
		cfg.EFIDisk.Volume, cfg.EFIDisk.SizeB = st+":0", 0
	}
	if cfg.TPM != nil {
		cfg.TPM.Volume = ""
	}
	if p.req.Unique {
		for slot, n := range cfg.Nets {
			n.MAC = ""
			cfg.Nets[slot] = n
		}
	}
	fill := func(ctx context.Context, cfg *api.VMConfig) error {
		for slot, f := range files {
			src := filepath.Join(stage, f.Name)
			switch {
			case slot == "efidisk":
				if cfg.EFIDisk == nil {
					continue
				}
				dst, _, err := m.Storage.Path(ctx, cfg.EFIDisk.Volume)
				if err != nil {
					return err
				}
				if _, err := copyFile(src, dst); err != nil {
					return fmt.Errorf("efidisk: %w", err)
				}
				log.Printf("efidisk: restored into %s", cfg.EFIDisk.Volume)
			case slot == "tpm":
				dir := m.vmd.TPMStateDir(cfg)
				if dir == "" {
					continue
				}
				if err := os.MkdirAll(dir, 0o711); err != nil {
					return err
				}
				if err := runCmd(ctx, "tar", "-C", dir, "-xpf", src, "--numeric-owner"); err != nil {
					return fmt.Errorf("tpm state: %w", err)
				}
				log.Printf("TPM state restored")
			default:
				d, ok := cfg.Disks[slot]
				if !ok {
					continue
				}
				dst, _, err := m.Storage.Path(ctx, d.Volume)
				if err != nil {
					return err
				}
				log.Printf("%s: writing %s (%s)", slot, d.Volume, humanBytes(f.Size))
				if err := qemuImg(ctx, "convert", "-n", "-O", d.Format, src, dst); err != nil {
					return fmt.Errorf("%s: %w", slot, err)
				}
			}
		}
		return nil
	}
	if err := m.vmd.Restore(ctx, cfg, fill, log); err != nil {
		return err
	}
	if p.req.Start {
		log.Printf("starting VM %d", cfg.VMID)
		return m.VM.Start(ctx, cfg.VMID)
	}
	return nil
}

func (m *Module) restoreCT(ctx context.Context, p *restorePlan, stage string, log tasks.Logger) error {
	if m.ctd == nil {
		return api.Unavailable("container driver not available")
	}
	spec, err := deepCopy(p.man.CT)
	if err != nil {
		return err
	}
	spec.VMID = p.req.VMID
	if p.req.Name != "" {
		spec.Hostname = p.req.Name
	}
	sizes := map[string]int64{}
	tars := map[string]string{}
	for _, f := range p.man.Files {
		tars[f.Slot] = filepath.Join(stage, f.Name)
		sizes[f.Slot] = f.Size
	}
	newVol := func(slot, vol string) string {
		gib := strconv.FormatFloat(float64(sizes[slot])/(1<<30), 'f', -1, 64)
		return p.targetStorage(sourceStorage(vol)) + ":" + gib
	}
	spec.RootFS.Volume = newVol("rootfs", spec.RootFS.Volume)
	for slot, mp := range spec.MountPoints {
		if strings.HasPrefix(mp.Volume, "/") {
			log.Printf("%s: bind mount %s kept", slot, mp.Volume)
			continue
		}
		if _, ok := tars[slot]; !ok {
			log.Printf("%s: not in the backup; created empty", slot)
		}
		mp.Volume = newVol(slot, mp.Volume)
		spec.MountPoints[slot] = mp
	}
	if p.req.Unique {
		for slot, n := range spec.Nets {
			n.MAC = ""
			spec.Nets[slot] = n
		}
	}
	if err := m.ctd.Restore(ctx, *spec, tars, log); err != nil {
		return err
	}
	if p.req.Start {
		log.Printf("starting CT %d", spec.VMID)
		return m.CT.Start(ctx, spec.VMID)
	}
	return nil
}
