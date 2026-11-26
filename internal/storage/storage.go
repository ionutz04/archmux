// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package storage: storage definitions, plugins and volume operations.
// Owned by WP-storage.
//
// Volume IDs are "storage:volname" (see api.VolID). volname layout for
// file-based storages (dir, nfs, btrfs):
//
//	images   <vmid>/vm-<vmid>-disk-<n>.<fmt>      dir/nfs: file images/<vmid>/vm-<vmid>-disk-<n>.<fmt>
//	                                              btrfs:   subvolume images/<vmid>/vm-<vmid>-disk-<n>/ holding disk.raw
//	         <vmid>/base-<vmid>-disk-<n>.<fmt>    template (base) images, same layout
//	rootdir  <vmid>/subvol-<vmid>-disk-<n>         directory (dir/nfs) or subvolume (btrfs) images/<vmid>/subvol-...
//	iso      iso/<file>.iso                        template/iso/<file>
//	vztmpl   vztmpl/<file>.tar.{xz,zst,gz}         template/cache/<file>
//	backup   backup/<file>                         dump/<file>
//	snippets snippets/<file>                       snippets/<file>
//	import   import/<file>                         import/<file>
//	(dir)    <file>                                a top-level file of the storage path: images adopted
//	                                              in place (e.g. libvirt-images:ubuntu2204.qcow2)
//
// Directory layout under the storage path (Proxmox layout): images/<vmid>/,
// template/iso/, template/cache/, dump/, snippets/, import/. Subdirectories
// are created by Activate only on a fresh (missing or empty) storage path;
// on an existing directory (adoption of /var/lib/libvirt/images) nothing is
// created until a volume of that content type is written.
//
// lvmthin volnames: vm-<vmid>-disk-<n> (thin LV, raw). Rootdir volumes are
// thin LVs with an ext4 filesystem and the LV tag "archmox-rootdir"; their
// Path format is "raw" (the CT layer mounts them). Snapshots are thin LVs
// named snap_<volname>_<snap>.
// zfspool: vm-<vmid>-disk-<n> (zvol) or subvol-... (stub; not implemented).
//
// Formats: Alloc takes "qcow2", "raw", "vmdk" or "subvol". "subvol" (or a
// name starting with "subvol-") allocates a container root directory; Path
// returns format "subvol" for directory volumes.
package storage

import (
	"context"

	"archmox.dev/archmox/internal/api"
)

// Features a volume supports on its storage.
type Features struct {
	Snapshot        bool     `json:"snapshot"`
	SnapshotVMState bool     `json:"snapshot_vmstate"` // RAM state can be saved alongside (qcow2 internal)
	Clone           bool     `json:"clone"`
	LinkedClone     bool     `json:"linked_clone"`
	Resize          bool     `json:"resize"`
	Formats         []string `json:"formats"`
}

// Plugin implements one storage type. Plugins are stateless; cfg carries
// everything. Methods run as root on the node that owns the operation.
type Plugin interface {
	Type() api.StorageType
	// Validate checks a config (no side effects).
	Validate(cfg *api.StorageConfig) error
	// Activate prepares the storage on this node: mkdir, mount NFS,
	// chattr +C on images/ for btrfs-backed dir storage, vgchange -ay.
	Activate(ctx context.Context, cfg *api.StorageConfig) error
	Deactivate(ctx context.Context, cfg *api.StorageConfig) error
	Status(ctx context.Context, cfg *api.StorageConfig) (api.StorageStatus, error)
	List(ctx context.Context, cfg *api.StorageConfig, content api.ContentType, vmid api.VMID) ([]api.Volume, error)
	// Info returns the listing entry of one volume (api.NotFound if missing).
	Info(ctx context.Context, cfg *api.StorageConfig, volname string) (api.Volume, error)
	// Alloc creates a volume; name "" = next free vm-<vmid>-disk-<n>
	// (subvol-<vmid>-disk-<n> for format "subvol").
	Alloc(ctx context.Context, cfg *api.StorageConfig, vmid api.VMID, name string, sizeBytes int64, format string) (volname string, err error)
	Free(ctx context.Context, cfg *api.StorageConfig, volname string) error
	// Path returns the host path (file or block device) and format.
	Path(ctx context.Context, cfg *api.StorageConfig, volname string) (path, format string, err error)
	Resize(ctx context.Context, cfg *api.StorageConfig, volname string, sizeBytes int64) error
	Snapshot(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error
	SnapshotRollback(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error
	SnapshotDelete(ctx context.Context, cfg *api.StorageConfig, volname, snap string) error
	// Clone copies (linked=false) or CoW-clones (linked=true, needs a
	// template/base volume) to a new volume owned by newVMID.
	Clone(ctx context.Context, cfg *api.StorageConfig, volname string, newVMID api.VMID, linked bool) (string, error)
	Features(cfg *api.StorageConfig, volname string) Features
}

// Manager is the consumer contract used by vm, ct, backup and adopt.
type Manager interface {
	Get(ctx context.Context, id string) (*api.StorageConfig, error)
	List(ctx context.Context) ([]api.StorageConfig, error)
	// Ensure creates or updates a storage definition (adoption, apply).
	Ensure(ctx context.Context, cfg api.StorageConfig) error
	// Path resolves a volid ("path:/abs" passes through) to host path + format.
	Path(ctx context.Context, volid string) (path, format string, err error)
	Alloc(ctx context.Context, storage string, vmid api.VMID, name string, sizeBytes int64, format string) (volid string, err error)
	Free(ctx context.Context, volid string) error
	Resize(ctx context.Context, volid string, sizeBytes int64) error
	Size(ctx context.Context, volid string) (int64, error)
	Snapshot(ctx context.Context, volid, snap string) error
	SnapshotRollback(ctx context.Context, volid, snap string) error
	SnapshotDelete(ctx context.Context, volid, snap string) error
	Clone(ctx context.Context, volid string, newVMID api.VMID, linked bool, targetStorage string) (string, error)
	Features(ctx context.Context, volid string) (Features, error)
	// FindByPath maps an absolute host path to a volid of an existing
	// storage (adoption). ok=false if no storage contains it.
	FindByPath(ctx context.Context, path string) (volid string, ok bool, err error)
}

var plugins = map[api.StorageType]Plugin{}

// RegisterPlugin is called from plugin init() functions.
func RegisterPlugin(p Plugin) { plugins[p.Type()] = p }

func PluginFor(t api.StorageType) (Plugin, bool) {
	p, ok := plugins[t]
	return p, ok
}
