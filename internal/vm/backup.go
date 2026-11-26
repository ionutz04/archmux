// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

// Backup/restore helpers for WP-backup (additive methods on the driver,
// not on hypervisor.Driver; internal/backup type-asserts them). Live
// backups use libvirt's virDomainBackupBegin in push mode (ARCHITECTURE
// §5.3: no state-changing QMP).

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/digitalocean/go-libvirt"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// BackupPush copies the disks of a running (or paused) VM with a libvirt
// push-mode backup job: targets maps a disk slot (virtio0, scsi1, ...) to
// a new qcow2 file. The copy is a point-in-time image of the moment the
// job starts (copy-before-write), so the guest keeps running. afterStart
// runs as soon as the job has started (thaw the guest file systems,
// resume a suspended guest). Disks not in targets are skipped.
func (d *driver) BackupPush(ctx context.Context, vmid api.VMID, targets map[string]string, afterStart func(), log tasks.Logger) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	l, dom, err := d.m.lv.domain(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return err
	}
	live, err := l.DomainGetXMLDesc(dom, 0)
	if err != nil {
		return lvErr(err)
	}
	bx, err := backupXML(live, targets)
	if err != nil {
		return err
	}
	// A stale finished job's statistics must not be mistaken for ours.
	start := time.Now()
	if err := l.DomainBackupBegin(dom, bx, nil, 0); err != nil {
		if afterStart != nil {
			afterStart()
		}
		return fmt.Errorf("backup-begin: %w", lvErr(err))
	}
	if afterStart != nil {
		afterStart()
	}
	log.Printf("libvirt backup job started (push mode, %d disk(s))", len(targets))
	last := -1
	for {
		select {
		case <-ctx.Done():
			_ = l.DomainAbortJob(dom)
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		typ, params, err := l.DomainGetJobStats(dom, 0)
		if err != nil {
			return lvErr(err)
		}
		if libvirt.DomainJobType(typ) == libvirt.DomainJobNone {
			break
		}
		done, total := jobParam(params, "disk_processed"), jobParam(params, "disk_total")
		if total > 0 {
			pct := int(done * 100 / total)
			log.Progress(float64(done) / float64(total))
			if pct/10 != last/10 {
				log.Printf("backup: %d%% (%d of %d MiB)", pct, done>>20, total>>20)
				last = pct
			}
		}
	}
	typ, params, err := l.DomainGetJobStats(dom, libvirt.DomainJobStatsCompleted)
	if err != nil {
		return lvErr(err)
	}
	switch libvirt.DomainJobType(typ) {
	case libvirt.DomainJobCompleted:
		log.Printf("libvirt backup job completed in %s", time.Since(start).Round(time.Second))
		return nil
	case libvirt.DomainJobNone:
		// Some libvirt versions drop completed stats without KEEP_COMPLETED;
		// the caller verifies the target files.
		return nil
	default:
		msg := jobParamString(params, "errmsg")
		if msg == "" {
			msg = fmt.Sprintf("job type %d", typ)
		}
		return fmt.Errorf("libvirt backup job failed: %s", msg)
	}
}

func jobParam(ps []libvirt.TypedParam, field string) uint64 {
	for _, p := range ps {
		if p.Field == field {
			switch v := p.Value.I.(type) {
			case uint64:
				return v
			case int64:
				return uint64(v)
			case uint32:
				return uint64(v)
			case int32:
				return uint64(v)
			}
		}
	}
	return 0
}

func jobParamString(ps []libvirt.TypedParam, field string) string {
	for _, p := range ps {
		if p.Field == field {
			if s, ok := p.Value.I.(string); ok {
				return s
			}
		}
	}
	return ""
}

// backupXML renders a <domainbackup mode='push'> for the live domain XML:
// every disk of targets gets a qcow2 file target, every other disk
// (CD-ROMs, excluded disks) backup='no'.
func backupXML(live string, targets map[string]string) (string, error) {
	root, err := ParseXML(live)
	if err != nil {
		return "", err
	}
	devs := root.Child("devices")
	if devs == nil {
		return "", fmt.Errorf("domain XML has no devices")
	}
	disks := El("disks")
	found := map[string]bool{}
	for _, dk := range devs.Children("disk") {
		t := dk.Child("target")
		if t == nil {
			continue
		}
		dev := t.Attr("dev")
		slot, _ := TargetSlot(dev, t.Attr("bus"))
		path, want := targets[slot]
		if dk.Attr("device") != "disk" || slot == "" || !want {
			disks.Add(El("disk", "name", dev, "backup", "no"))
			continue
		}
		found[slot] = true
		disks.Add(El("disk", "name", dev, "backup", "yes", "type", "file").Add(
			El("driver", "type", "qcow2"),
			El("target", "file", path),
		))
	}
	for slot := range targets {
		if !found[slot] {
			return "", fmt.Errorf("disk %s is not attached to the running domain", slot)
		}
	}
	return El("domainbackup", "mode", "push").Add(disks).String(), nil
}

// DomainLabel returns the DAC owner (uid:gid) QEMU runs as for a running
// domain ("" if unknown), so backup targets can be made writable for it.
func (d *driver) DomainLabel(ctx context.Context, vmid api.VMID) (uid, gid int, ok bool) {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return 0, 0, false
	}
	x, err := d.m.lv.xmlLive(ctx, cfg.Libvirt.DomainName)
	if err != nil {
		return 0, 0, false
	}
	root, err := ParseXML(x)
	if err != nil {
		return 0, 0, false
	}
	for _, sl := range root.Children("seclabel") {
		if sl.Attr("model") != "dac" {
			continue
		}
		if lb := sl.Child("label"); lb != nil {
			var u, g int
			if _, err := fmt.Sscanf(strings.TrimSpace(lb.Str()), "+%d:+%d", &u, &g); err == nil {
				return u, g, true
			}
		}
	}
	return 0, 0, false
}

// TPMStateDir returns libvirt's swtpm state directory of a VM.
func (d *driver) TPMStateDir(cfg *api.VMConfig) string {
	if cfg.TPM == nil || cfg.Libvirt.UUID == "" {
		return ""
	}
	return "/var/lib/libvirt/swtpm/" + cfg.Libvirt.UUID
}

// Restore creates a VM from a config taken from a backup. Disks with an
// allocation volume ("<storage>:<size>M") are allocated, then fill copies
// the archived data into the allocated volumes (cfg carries their volids)
// before the domain is defined. The cloud-init ISO is regenerated; the
// UUID is new. cfg.VMID must be free (the caller destroys an existing
// guest first when overwriting).
func (d *driver) Restore(ctx context.Context, cfg *api.VMConfig, fill func(ctx context.Context, cfg *api.VMConfig) error, log tasks.Logger) error {
	if err := d.ready(); err != nil {
		return err
	}
	m := d.m
	cfg.Lock, cfg.Digest, cfg.Template = "", "", false
	cfg.Libvirt = api.LibvirtBinding{}
	cfg.ManagedBy = ""
	applyDefaults(cfg)
	if err := validateConfig(cfg); err != nil {
		return err
	}
	vmid, err := m.allocVMID(ctx, cfg.VMID, cfg.Name)
	if err != nil {
		return err
	}
	cfg.VMID = vmid
	cfg.Node = m.deps.Node
	cfg.Lock = api.LockCreate
	cfg.Libvirt = api.LibvirtBinding{DomainName: m.deps.Config.Libvirt.DomainPrefix + vmid.String(), UUID: randomUUID()}
	if _, err := m.saveConfig(ctx, cfg, store.MustNotExist); err != nil {
		_ = m.releaseVMID(ctx, vmid)
		return err
	}
	err = func() error {
		if err := m.allocateDisks(ctx, cfg, "", log); err != nil {
			return err
		}
		if cfg.BIOS == "ovmf" && cfg.EFIDisk != nil {
			if err := m.allocateEFIDisk(ctx, cfg, log); err != nil {
				return err
			}
		}
		if _, err := m.saveConfig(ctx, cfg, store.AnyRevision); err != nil {
			return err
		}
		if fill != nil {
			if err := fill(ctx, cfg); err != nil {
				return err
			}
		}
		if cfg.CloudInit != nil {
			if _, err := m.ensureCloudInit(ctx, cfg, true); err != nil {
				return fmt.Errorf("cloud-init: %w", err)
			}
		}
		if _, err := m.define(ctx, cfg); err != nil {
			return err
		}
		cfg.Lock = ""
		_, err := m.saveConfig(ctx, cfg, store.AnyRevision)
		return err
	}()
	if err != nil {
		log.Printf("restore failed: %v; cleaning up", err)
		m.undoCreate(context.WithoutCancel(ctx), cfg)
		return err
	}
	log.Printf("VM %d (%s) restored as libvirt domain %s", cfg.VMID, cfg.Name, cfg.Libvirt.DomainName)
	m.publish(EventGuestConfig, cfg.VMID, cfg)
	return nil
}

// Destroy removes a stopped VM with its volumes (restore with force).
func (d *driver) Destroy(ctx context.Context, vmid api.VMID, log tasks.Logger) error {
	cfg, err := d.cfg(ctx, vmid)
	if err != nil {
		return err
	}
	if cfg.Protection {
		return api.Conflict("VM %d is protected", vmid)
	}
	if cfg.Libvirt.Adopted {
		return api.Conflict("VM %d is an adopted domain; release or delete it explicitly", vmid)
	}
	if st, err := d.m.lv.state(ctx, cfg.Libvirt.DomainName); err == nil && isActive(st) {
		return api.Conflict("VM %d is running; stop it first", vmid)
	}
	if d.m.Storage != nil {
		for _, snap := range d.snapshotNames(ctx, cfg) {
			return api.Conflict("VM %d has snapshot %q; delete its snapshots first", vmid, snap)
		}
	}
	return d.m.destroy(ctx, cfg, true, false, log)
}

func (d *driver) snapshotNames(ctx context.Context, cfg *api.VMConfig) []string {
	snaps, err := d.m.listSnapshots(ctx, cfg)
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range snaps {
		if s.Name != "" && s.Name != "current" {
			out = append(out, s.Name)
		}
	}
	return out
}
