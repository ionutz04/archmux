// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	sddbus "github.com/coreos/go-systemd/v22/dbus"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/tasks"
)

// DiskInfo is one entry of GET /nodes/{node}/disks/list (OpenAPI "Disk").
type DiskInfo struct {
	DevPath string `json:"devpath"`
	Model   string `json:"model,omitempty"`
	Serial  string `json:"serial,omitempty"`
	Size    int64  `json:"size"`
	Type    string `json:"type"` // nvme ssd hdd usb unknown
	Used    string `json:"used,omitempty"`
	Health  string `json:"health,omitempty"`
	Wearout int    `json:"wearout,omitempty"`
}

// blockDev is a node of `lsblk -J` output.
type blockDev struct {
	Name        string     `json:"name"`
	Path        string     `json:"path"`
	Type        string     `json:"type"`
	Size        int64      `json:"size"`
	Model       string     `json:"model"`
	Serial      string     `json:"serial"`
	Rota        bool       `json:"rota"`
	Tran        string     `json:"tran"`
	FSType      string     `json:"fstype"`
	PTType      string     `json:"pttype"`
	Mountpoint  string     `json:"mountpoint"`
	Mountpoints []string   `json:"mountpoints"`
	Children    []blockDev `json:"children"`
}

// lsblkJSON returns `lsblk -J` output (replaceable in tests).
var lsblkJSON = func(ctx context.Context) ([]byte, error) {
	return run(ctx, "lsblk", "-J", "-b", "-o", "NAME,PATH,TYPE,SIZE,MODEL,SERIAL,ROTA,TRAN,FSTYPE,PTTYPE,MOUNTPOINTS")
}

func readBlockDevs(ctx context.Context) ([]blockDev, error) {
	out, err := lsblkJSON(ctx)
	if err != nil {
		return nil, err
	}
	var r struct {
		Blockdevices []blockDev `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, fmt.Errorf("lsblk: %w", err)
	}
	return r.Blockdevices, nil
}

func (d blockDev) mounts() []string {
	var out []string
	for _, m := range append(d.Mountpoints, d.Mountpoint) {
		if m != "" {
			out = append(out, m)
		}
	}
	return out
}

// walk visits d and all descendants.
func (d blockDev) walk(fn func(blockDev)) {
	fn(d)
	for _, c := range d.Children {
		c.walk(fn)
	}
}

// usage summarises what holds the device ("" = unused).
func (d blockDev) usage() string {
	var mounted, luks, lvm, zfs, swap, raid, fs bool
	d.walk(func(x blockDev) {
		if len(x.mounts()) > 0 {
			mounted = true
		}
		switch {
		case x.FSType == "crypto_LUKS" || x.Type == "crypt":
			luks = true
		case x.FSType == "LVM2_member" || x.Type == "lvm":
			lvm = true
		case x.FSType == "zfs_member":
			zfs = true
		case x.FSType == "swap":
			swap = true
		case strings.HasPrefix(x.Type, "raid") || x.FSType == "linux_raid_member":
			raid = true
		case x.FSType != "":
			fs = true
		}
	})
	switch {
	case mounted:
		return "mounted"
	case luks:
		return "LUKS"
	case lvm:
		return "LVM"
	case zfs:
		return "ZFS"
	case raid:
		return "RAID"
	case swap:
		return "swap"
	case len(d.Children) > 0:
		return "partitions"
	case fs:
		return d.FSType
	case d.PTType != "":
		return d.PTType + " partition table"
	}
	return ""
}

// inUse reports why a device must not be touched by destructive
// operations ("" = it may be wiped): a mounted filesystem (incl. root and
// active swap), an open LUKS mapping, active LVM/RAID/device-mapper
// holders.
func (d blockDev) inUse() string {
	reason := ""
	d.walk(func(x blockDev) {
		if reason != "" {
			return
		}
		if m := x.mounts(); len(m) > 0 {
			reason = fmt.Sprintf("%s is mounted on %s", x.Path, strings.Join(m, ","))
			return
		}
		switch {
		case x.Type == "crypt":
			reason = fmt.Sprintf("%s is an open LUKS device (%s)", x.Path, x.Name)
		case x.Type == "lvm" || strings.HasPrefix(x.Type, "raid") || x.Type == "dm" || x.Type == "mpath":
			reason = fmt.Sprintf("%s is in use by %s %s", d.Path, x.Type, x.Name)
		}
	})
	return reason
}

func diskType(d blockDev) string {
	switch {
	case d.Tran == "usb":
		return "usb"
	case d.Tran == "nvme" || strings.HasPrefix(d.Name, "nvme"):
		return "nvme"
	case d.Type != "disk":
		return "unknown"
	case d.Rota:
		return "hdd"
	}
	return "ssd"
}

// ListDisks returns the physical disks of the node.
func ListDisks(ctx context.Context) ([]DiskInfo, error) {
	devs, err := readBlockDevs(ctx)
	if err != nil {
		return nil, err
	}
	out := []DiskInfo{}
	for _, d := range devs {
		if d.Type != "disk" || strings.HasPrefix(d.Name, "zram") {
			continue
		}
		out = append(out, DiskInfo{
			DevPath: d.Path, Model: strings.TrimSpace(d.Model), Serial: strings.TrimSpace(d.Serial),
			Size: d.Size, Type: diskType(d), Used: d.usage(),
		})
	}
	return out, nil
}

func (m *Module) listDisks(req *server.Request) (any, error) { return ListDisks(req.Context()) }

// findDisk locates a whole disk (or, in tests, a loop device) by path.
func (m *Module) findDisk(ctx context.Context, path string) (blockDev, error) {
	devs, err := readBlockDevs(ctx)
	if err != nil {
		return blockDev{}, err
	}
	if r, err := filepath.EvalSymlinks(path); err == nil {
		path = r
	}
	for _, d := range devs {
		if d.Path == path && (d.Type == "disk" || (m.allowLoop && d.Type == "loop")) {
			return d, nil
		}
	}
	var other *blockDev
	for _, d := range devs {
		d.walk(func(x blockDev) {
			if x.Path == path && other == nil {
				other = &x
			}
		})
	}
	if other != nil {
		return blockDev{}, api.BadRequest("%s is a %s, not a whole disk", path, other.Type)
	}
	return blockDev{}, api.NotFound("disk %s not found", path)
}

func (m *Module) diskSmart(req *server.Request) (any, error) {
	d, err := m.findDisk(req.Context(), req.HTTP.URL.Query().Get("disk"))
	if err != nil {
		return nil, err
	}
	if !have("smartctl") {
		return nil, api.Unavailable("smartctl not found (install smartmontools)")
	}
	// smartctl's exit status is a bit mask that is non-zero for many
	// healthy disks; the JSON document is what matters.
	out, _ := run(req.Context(), "smartctl", "-j", "-a", d.Path)
	var doc json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("smartctl %s: no JSON output", d.Path)
	}
	return doc, nil
}

// DiskOpRequest is the body of POST /nodes/{node}/disks/{operation}.
type DiskOpRequest struct {
	Disk       string `json:"disk"`
	Confirm    string `json:"confirm"`
	Name       string `json:"name,omitempty"`
	Filesystem string `json:"filesystem,omitempty"`
	AddStorage bool   `json:"add_storage,omitempty"`
}

// checkDiskOp validates a destructive operation; it returns the disk.
func (m *Module) checkDiskOp(ctx context.Context, op string, r *DiskOpRequest) (blockDev, error) {
	switch op {
	case "wipe", "initgpt", "lvmthin", "directory":
	default:
		return blockDev{}, api.NotFound("unknown disk operation %q", op)
	}
	if r.Disk == "" || r.Confirm != r.Disk {
		return blockDev{}, api.Validation(map[string]string{"confirm": "must equal disk"})
	}
	d, err := m.findDisk(ctx, r.Disk)
	if err != nil {
		return blockDev{}, err
	}
	if why := d.inUse(); why != "" {
		return blockDev{}, api.Conflict("refusing to modify %s: %s", d.Path, why)
	}
	if op != "wipe" && d.usage() != "" {
		return blockDev{}, api.Conflict("%s is not empty (%s); wipe it first", d.Path, d.usage())
	}
	switch op {
	case "lvmthin":
		if !lvmNameRe.MatchString(r.Name) || !api.StorageIDRe.MatchString(r.Name) {
			return blockDev{}, api.Validation(map[string]string{"name": "required: volume group / storage name"})
		}
		if err := needLVM(); err != nil {
			return blockDev{}, err
		}
	case "directory":
		if !api.StorageIDRe.MatchString(r.Name) {
			return blockDev{}, api.Validation(map[string]string{"name": "required: storage name"})
		}
		if r.Filesystem == "" {
			r.Filesystem = "ext4"
		}
		if r.Filesystem != "ext4" && r.Filesystem != "xfs" && r.Filesystem != "btrfs" {
			return blockDev{}, api.Validation(map[string]string{"filesystem": "must be ext4, xfs or btrfs"})
		}
		if !have("mkfs." + r.Filesystem) {
			return blockDev{}, api.Unavailable("mkfs.%s not found", r.Filesystem)
		}
	}
	if r.AddStorage {
		if op != "lvmthin" && op != "directory" {
			return blockDev{}, api.BadRequest("add_storage is only valid for lvmthin and directory")
		}
		if _, err := m.mgr.Get(ctx, r.Name); err == nil {
			return blockDev{}, api.Conflict("storage %s already exists", r.Name)
		}
	}
	return d, nil
}

func (m *Module) diskOperation(req *server.Request) (any, error) {
	op := req.PathValue("operation")
	var r DiskOpRequest
	if err := req.Decode(&r); err != nil {
		return nil, err
	}
	if r.AddStorage {
		if err := req.Check("/storage", auth.DatastoreAllocate); err != nil {
			return nil, err
		}
	}
	d, err := m.checkDiskOp(req.Context(), op, &r)
	if err != nil {
		return nil, err
	}
	return m.startTask(req, "disk"+op, filepath.Base(d.Path), func(ctx context.Context, log tasks.Logger) error {
		return m.runDiskOp(ctx, op, r, log)
	})
}

// runDiskOp re-checks the guards (state may have changed) and runs op.
func (m *Module) runDiskOp(ctx context.Context, op string, r DiskOpRequest, log tasks.Logger) error {
	d, err := m.checkDiskOp(ctx, op, &r)
	if err != nil {
		return err
	}
	step := func(name string, args ...string) error {
		log.Printf("%s %s", name, strings.Join(args, " "))
		_, err := run(ctx, name, args...)
		return err
	}
	switch op {
	case "wipe":
		var parts []string
		d.walk(func(x blockDev) {
			if x.Path != d.Path {
				parts = append(parts, x.Path)
			}
		})
		for _, p := range parts {
			if err := step("wipefs", "-a", "-f", p); err != nil {
				return err
			}
		}
		if err := step("wipefs", "-a", "-f", d.Path); err != nil {
			return err
		}
		return zeroHead(d.Path, 1<<20)
	case "initgpt":
		log.Printf("sfdisk %s (label: gpt)", d.Path)
		_, err := runInput(ctx, []byte("label: gpt\n"), "sfdisk", "-q", d.Path)
		return err
	case "lvmthin":
		if err := step("pvcreate", "-y", d.Path); err != nil {
			return err
		}
		if err := step("vgcreate", r.Name, d.Path); err != nil {
			return err
		}
		if err := step("lvcreate", "-y", "--type", "thin-pool", "-l", "95%FREE", "-n", r.Name, r.Name); err != nil {
			return err
		}
		if r.AddStorage {
			return m.addDiskStorage(ctx, api.StorageConfig{ID: r.Name, Type: api.StorageLVMThin, VGName: r.Name, ThinPool: r.Name,
				Content: []api.ContentType{api.ContentImages, api.ContentRootdir}}, log)
		}
		return nil
	case "directory":
		return m.makeDirectory(ctx, d, r, log)
	}
	return api.NotFound("unknown disk operation %q", op)
}

func zeroHead(path string, n int) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(make([]byte, n))
	return err
}

func (m *Module) addDiskStorage(ctx context.Context, cfg api.StorageConfig, log tasks.Logger) error {
	if m.deps != nil {
		cfg.Nodes = []string{m.deps.Node}
	}
	if _, err := m.mgr.Create(ctx, cfg); err != nil {
		return err
	}
	log.Printf("added storage %s", cfg.ID)
	return nil
}

// makeDirectory partitions the disk, creates a filesystem and mounts it
// with a persistent systemd mount unit, then optionally adds a dir storage.
func (m *Module) makeDirectory(ctx context.Context, d blockDev, r DiskOpRequest, log tasks.Logger) error {
	log.Printf("sfdisk %s (gpt, one Linux partition)", d.Path)
	if _, err := runInput(ctx, []byte("label: gpt\n,,L\n"), "sfdisk", "-q", d.Path); err != nil {
		return err
	}
	_, _ = run(ctx, "udevadm", "settle")
	var part string
	waitFor(ctx, 10*time.Second, func() bool {
		if nd, err := m.findDisk(ctx, d.Path); err == nil && len(nd.Children) == 1 {
			part = nd.Children[0].Path
		}
		return part != ""
	})
	if part == "" {
		return fmt.Errorf("partition of %s did not appear", d.Path)
	}
	mkfs := []string{"-q"}
	if r.Filesystem != "ext4" {
		mkfs = []string{"-f"}
	}
	log.Printf("mkfs.%s %s", r.Filesystem, part)
	if _, err := run(ctx, "mkfs."+r.Filesystem, append(mkfs, part)...); err != nil {
		return err
	}
	out, err := run(ctx, "blkid", "-s", "UUID", "-o", "value", part)
	if err != nil {
		return err
	}
	uuid := strings.TrimSpace(string(out))
	where := filepath.Join(NFSMountRoot, r.Name)
	if err := m.persistentMount(ctx, "/dev/disk/by-uuid/"+uuid, where, r.Filesystem, log); err != nil {
		return err
	}
	if r.AddStorage {
		return m.addDiskStorage(ctx, api.StorageConfig{ID: r.Name, Type: api.StorageDir, Path: where,
			Content: []api.ContentType{api.ContentImages, api.ContentRootdir, api.ContentISO, api.ContentVZTmpl, api.ContentBackup, api.ContentSnippets}}, log)
	}
	return nil
}

// persistentMount writes a mount unit to the state dir and has systemd
// link, enable and start it (PID 1 writes /etc, which is read-only for
// the daemon).
func (m *Module) persistentMount(ctx context.Context, what, where, fstype string, log tasks.Logger) error {
	if m.unitDir == "" {
		return api.Unavailable("no unit directory configured")
	}
	if err := os.MkdirAll(m.unitDir, 0o755); err != nil {
		return err
	}
	name := MountUnitName(where)
	file := filepath.Join(m.unitDir, name)
	unitText := fmt.Sprintf("# Created by archmox (disks/directory)\n[Unit]\nDescription=archmox directory storage %s\n\n[Mount]\nWhat=%s\nWhere=%s\nType=%s\nOptions=defaults\n\n[Install]\nWantedBy=multi-user.target\n", filepath.Base(where), what, where, fstype)
	if err := os.WriteFile(file, []byte(unitText), 0o644); err != nil {
		return err
	}
	conn, err := sddbus.NewSystemConnectionContext(ctx)
	if err != nil {
		return api.Unavailable("systemd D-Bus: %v", err)
	}
	defer conn.Close()
	if _, err := conn.LinkUnitFilesContext(ctx, []string{file}, false, true); err != nil {
		return fmt.Errorf("link %s: %w", file, err)
	}
	if _, _, err := conn.EnableUnitFilesContext(ctx, []string{name}, false, true); err != nil {
		return fmt.Errorf("enable %s: %w", name, err)
	}
	if err := conn.ReloadContext(ctx); err != nil {
		return err
	}
	ch := make(chan string, 1)
	if _, err := conn.StartUnitContext(ctx, name, "replace", ch); err != nil {
		return err
	}
	if err := waitJob(ctx, ch, "mount "+where); err != nil {
		return err
	}
	log.Printf("mounted %s on %s (%s, enabled)", what, where, name)
	return nil
}
