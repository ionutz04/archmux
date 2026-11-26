// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// ovmfVarsTemplate is copied into a new efidisk volume (Arch edk2-ovmf).
var ovmfVarsTemplates = []string{"/usr/share/edk2/x64/OVMF_VARS.4m.fd", "/usr/share/edk2/x64/OVMF_VARS.fd", "/usr/share/OVMF/OVMF_VARS.fd"}

// allocVolRe matches "<storage>:<size>" with size in GiB (or with a G/M suffix).
var allocVolRe = regexp.MustCompile(`^([a-z][a-z0-9_.-]{0,63}):(\d+)([GgMm]?)$`)

// parseAllocVolume returns storage and byte size for "<storage>:<size>".
func parseAllocVolume(v string) (storage string, size int64, ok bool) {
	m := allocVolRe.FindStringSubmatch(v)
	if m == nil {
		return "", 0, false
	}
	n, _ := strconv.ParseInt(m[2], 10, 64)
	switch strings.ToUpper(m[3]) {
	case "M":
		return m[1], n << 20, true
	default:
		return m[1], n << 30, true
	}
}

type createReq struct {
	api.VMConfig
	Start      bool   `json:"start,omitempty"`
	ImportFrom string `json:"import_from,omitempty"`
}

func (m *Module) hCreate(r *server.Request) (any, error) {
	var req createReq
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	cfg := req.VMConfig
	ctx := r.Context()
	if cfg.Libvirt.Adopted || cfg.Lock != "" {
		return nil, api.BadRequest("libvirt and lock are read-only")
	}
	applyDefaults(&cfg)
	if err := validateConfig(&cfg); err != nil {
		return nil, err
	}
	// Fine-grained permissions: storage space and network use.
	for slot, d := range cfg.Disks {
		if st, _, ok := parseAllocVolume(d.Volume); ok {
			if err := r.Check("/storage/"+st, auth.DatastoreAllocateSpace); err != nil {
				return nil, api.Forbidden("disks.%s: %v", slot, err)
			}
		}
	}
	for slot, n := range cfg.Nets {
		if err := r.Check("/network/"+m.deps.Node+"/"+n.Network, auth.NetworkUse); err != nil {
			return nil, api.Forbidden("nets.%s: %v", slot, err)
		}
	}
	machine, err := m.lv.pinMachine(ctx, cfg.Machine)
	if err != nil {
		return nil, err
	}
	cfg.Machine = machine
	if cfg.Name == "" && cfg.VMID != 0 {
		cfg.Name = "vm" + cfg.VMID.String()
	}
	vmid, err := m.allocVMID(ctx, cfg.VMID, cfg.Name)
	if err != nil {
		return nil, err
	}
	cfg.VMID = vmid
	if cfg.Name == "" {
		cfg.Name = "vm" + vmid.String()
	}
	cfg.Node = m.deps.Node
	cfg.Lock = api.LockCreate
	cfg.Libvirt = api.LibvirtBinding{DomainName: m.deps.Config.Libvirt.DomainPrefix + vmid.String(), UUID: randomUUID()}
	if req.ImportFrom != "" {
		n := 0
		for _, d := range cfg.Disks {
			if _, size, ok := parseAllocVolume(d.Volume); ok && size == 0 {
				n++
			}
		}
		if n != 1 {
			_ = m.releaseVMID(ctx, vmid)
			return nil, api.BadRequest("import_from needs exactly one disk with volume \"<storage>:0\"")
		}
	}
	// Reserve the config now so the VM is visible (locked) while the task runs.
	if _, err := m.saveConfig(ctx, &cfg, 0); err != nil {
		_ = m.releaseVMID(ctx, vmid)
		return nil, err
	}
	return m.startTask(r, "qmcreate", vmid, "", func(ctx context.Context, log tasks.Logger) error {
		err := m.create(ctx, &cfg, req.ImportFrom, log)
		if err != nil {
			log.Printf("create failed: %v; cleaning up", err)
			m.undoCreate(context.Background(), &cfg)
			return err
		}
		if req.Start {
			return m.start(ctx, &cfg, log)
		}
		return nil
	})
}

// create runs inside the qmcreate task: allocate volumes, build cloud-init
// and firmware state, define the domain and store config + base XML.
func (m *Module) create(ctx context.Context, cfg *api.VMConfig, importFrom string, log tasks.Logger) error {
	if err := m.allocateDisks(ctx, cfg, importFrom, log); err != nil {
		return err
	}
	if cfg.BIOS == "ovmf" && cfg.EFIDisk != nil {
		if err := m.allocateEFIDisk(ctx, cfg, log); err != nil {
			return err
		}
	}
	if cfg.CloudInit != nil {
		if _, err := m.ensureCloudInit(ctx, cfg, true); err != nil {
			return fmt.Errorf("cloud-init: %w", err)
		}
		log.Printf("cloud-init ISO generated")
	}
	if _, err := m.define(ctx, cfg); err != nil {
		return err
	}
	cfg.Lock = ""
	if _, err := m.saveConfig(ctx, cfg, store.AnyRevision); err != nil {
		return err
	}
	log.Printf("VM %d (%s) defined as libvirt domain %s", cfg.VMID, cfg.Name, cfg.Libvirt.DomainName)
	m.publish(EventGuestConfig, cfg.VMID, cfg)
	return nil
}

// undoCreate removes what a failed create left behind.
func (m *Module) undoCreate(ctx context.Context, cfg *api.VMConfig) {
	if l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName); err == nil {
		_ = l.DomainUndefineFlags(d, libvirt.DomainUndefineNvram|libvirt.DomainUndefineSnapshotsMetadata|libvirt.DomainUndefineTpm)
	}
	m.freeDisks(ctx, cfg, nil)
	_ = m.deleteGuestKeys(ctx, cfg.VMID)
	_ = m.releaseVMID(ctx, cfg.VMID)
}

// allocateDisks turns "<storage>:<size>" volumes into real volumes.
func (m *Module) allocateDisks(ctx context.Context, cfg *api.VMConfig, importFrom string, log tasks.Logger) error {
	for _, slot := range SortedDiskSlots(cfg.Disks) {
		d := cfg.Disks[slot]
		st, size, ok := parseAllocVolume(d.Volume)
		if !ok {
			continue
		}
		if m.Storage == nil {
			return api.Unavailable("storage manager not available: cannot allocate %s", d.Volume)
		}
		format := d.Format
		if format == "" {
			format = "qcow2"
		}
		if size == 0 && importFrom != "" {
			srcPath, err := m.resolveImportSource(ctx, importFrom)
			if err != nil {
				return err
			}
			size, err = imageVirtualSize(ctx, srcPath)
			if err != nil {
				return err
			}
			volid, err := m.Storage.Alloc(ctx, st, cfg.VMID, "", size, format)
			if err != nil {
				return fmt.Errorf("%s: %w", slot, err)
			}
			dst, _, err := m.Storage.Path(ctx, volid)
			if err != nil {
				return err
			}
			log.Printf("%s: importing %s into %s", slot, srcPath, volid)
			if err := convertImage(ctx, srcPath, dst, format); err != nil {
				return err
			}
			d.Volume, d.Format, d.SizeB = volid, format, size
			cfg.Disks[slot] = d
			continue
		}
		if size == 0 {
			return api.BadRequest("disks.%s: size must be > 0", slot)
		}
		volid, err := m.Storage.Alloc(ctx, st, cfg.VMID, "", size, format)
		if err != nil {
			return fmt.Errorf("%s: %w", slot, err)
		}
		log.Printf("%s: allocated %s (%d MiB, %s)", slot, volid, size>>20, format)
		d.Volume, d.Format, d.SizeB = volid, format, size
		cfg.Disks[slot] = d
	}
	// record sizes of existing volumes
	for slot, d := range cfg.Disks {
		if d.SizeB == 0 && d.Media != "cdrom" && m.Storage != nil && !strings.HasPrefix(d.Volume, api.PathStorage+":") && d.Volume != "none" {
			if s, err := m.Storage.Size(ctx, d.Volume); err == nil {
				d.SizeB = s
				cfg.Disks[slot] = d
			}
		}
	}
	return nil
}

func (m *Module) resolveImportSource(ctx context.Context, src string) (string, error) {
	if strings.HasPrefix(src, "/") {
		return src, nil
	}
	if m.Storage == nil {
		return "", api.Unavailable("storage manager not available to resolve %s", src)
	}
	p, _, err := m.Storage.Path(ctx, src)
	return p, err
}

func imageVirtualSize(ctx context.Context, path string) (int64, error) {
	out, err := exec.CommandContext(ctx, "qemu-img", "info", "--output=json", path).Output()
	if err != nil {
		return 0, fmt.Errorf("qemu-img info %s: %w", path, err)
	}
	var info struct {
		VirtualSize int64 `json:"virtual-size"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return 0, err
	}
	return info.VirtualSize, nil
}

func convertImage(ctx context.Context, src, dst, format string) error {
	cmd := exec.CommandContext(ctx, "qemu-img", "convert", "-O", format, src, dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("qemu-img convert: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// allocateEFIDisk creates the NVRAM volume from the OVMF VARS template.
func (m *Module) allocateEFIDisk(ctx context.Context, cfg *api.VMConfig, log tasks.Logger) error {
	st, _, ok := parseAllocVolume(cfg.EFIDisk.Volume)
	if !ok {
		return nil // existing volume or path
	}
	if m.Storage == nil {
		return api.Unavailable("storage manager not available: cannot allocate efidisk")
	}
	var tmpl string
	for _, t := range ovmfVarsTemplates {
		if _, err := os.Stat(t); err == nil {
			tmpl = t
			break
		}
	}
	if tmpl == "" {
		return api.NotSupported("no OVMF VARS template found (edk2-ovmf installed?)")
	}
	data, err := os.ReadFile(tmpl)
	if err != nil {
		return err
	}
	volid, err := m.Storage.Alloc(ctx, st, cfg.VMID, "vm-"+cfg.VMID.String()+"-efidisk.raw", int64(len(data)), "raw")
	if err != nil {
		return fmt.Errorf("efidisk: %w", err)
	}
	path, _, err := m.Storage.Path(ctx, volid)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	cfg.EFIDisk.Volume, cfg.EFIDisk.Format, cfg.EFIDisk.SizeB = volid, "raw", int64(len(data))
	log.Printf("efidisk: %s from %s", volid, filepath.Base(tmpl))
	return nil
}

// freeDisks releases every archmox-managed volume of cfg (path: volumes
// are never touched). keep lists volids to retain.
func (m *Module) freeDisks(ctx context.Context, cfg *api.VMConfig, keep map[string]bool) {
	if m.Storage == nil {
		return
	}
	free := func(vol string) {
		if vol == "" || vol == "none" || vol == "cdrom" || strings.HasPrefix(vol, api.PathStorage+":") || keep[vol] {
			return
		}
		if _, _, ok := parseAllocVolume(vol); ok {
			return
		}
		if err := m.Storage.Free(ctx, vol); err != nil && !api.IsCode(err, api.CodeNotFound) {
			m.log.Warn("free volume", "volid", vol, "err", err)
		}
	}
	for _, d := range cfg.Disks {
		if d.Media != "cdrom" {
			free(d.Volume)
		} else if strings.Contains(d.Volume, "-cloudinit.") {
			free(d.Volume)
		}
	}
	if cfg.EFIDisk != nil {
		free(cfg.EFIDisk.Volume)
	}
	if cfg.TPM != nil && cfg.TPM.Volume != "" {
		free(cfg.TPM.Volume)
	}
}

// ---------------------------------------------------------------- delete

func (m *Module) hDelete(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	q := r.HTTP.URL.Query()
	destroyDisks := q.Get("destroy_unreferenced_disks") != "false" && q.Get("destroy_unreferenced_disks") != "0"
	keepDomain := q.Get("keep_domain") == "true" || q.Get("keep_domain") == "1"
	if cfg.Protection {
		return nil, api.Conflict("VM %d is protected", cfg.VMID)
	}
	if cfg.Lock != "" {
		return nil, api.Locked("VM %d is locked (%s)", cfg.VMID, cfg.Lock)
	}
	if err := m.requireStopped(r.Context(), cfg, "delete it"); err != nil && !keepDomain {
		return nil, err
	}
	return m.startTask(r, "qmdestroy", cfg.VMID, "", func(ctx context.Context, log tasks.Logger) error {
		return m.destroy(ctx, cfg, destroyDisks, keepDomain, log)
	})
}

func (m *Module) destroy(ctx context.Context, cfg *api.VMConfig, destroyDisks, keepDomain bool, log tasks.Logger) error {
	l, d, err := m.lv.domain(ctx, cfg.Libvirt.DomainName)
	switch {
	case err == nil && keepDomain:
		log.Printf("removing archmox metadata from domain %s (domain kept)", cfg.Libvirt.DomainName)
		if err := m.driver.RemoveMetadata(ctx, cfg.Libvirt.DomainName); err != nil {
			return err
		}
	case err == nil:
		st, _, _ := l.DomainGetState(d, 0)
		if isActive(libvirt.DomainState(st)) {
			return api.Conflict("VM %d is running", cfg.VMID)
		}
		flags := libvirt.DomainUndefineSnapshotsMetadata | libvirt.DomainUndefineCheckpointsMetadata | libvirt.DomainUndefineTpm
		if cfg.EFIDisk == nil {
			flags |= libvirt.DomainUndefineNvram
		} else {
			flags |= libvirt.DomainUndefineKeepNvram
		}
		if err := l.DomainUndefineFlags(d, flags); err != nil {
			return lvErr(err)
		}
		log.Printf("domain %s undefined", cfg.Libvirt.DomainName)
	case !api.IsCode(err, api.CodeNotFound):
		return err
	}
	if destroyDisks && !keepDomain {
		m.freeDisks(ctx, cfg, nil)
		log.Printf("volumes released")
	}
	if err := m.deleteGuestKeys(ctx, cfg.VMID); err != nil {
		return err
	}
	if err := m.releaseVMID(ctx, cfg.VMID); err != nil {
		return err
	}
	m.publish(EventGuestConfig, cfg.VMID, map[string]any{"vmid": cfg.VMID, "deleted": true})
	return nil
}
