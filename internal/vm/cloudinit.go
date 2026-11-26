// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// Cloud-init (VM-14, docs/ARCHITECTURE.md §5.7): a NoCloud ISO (label
// "cidata") with user-data, meta-data and network-config is generated
// in-process and attached as a CD-ROM on ide2 (or the existing cloud-init
// slot). It is regenerated on PUT .../cloudinit and at start when the
// inputs changed; the input hash lives at /guests/qemu/<vmid>/cloudinit.

const cloudInitSlot = "ide2"

// cloudInitSlotFor picks the CD-ROM slot for the seed ISO: ide2 on i440fx
// machines (Proxmox convention). q35 has no IDE controller; the seed goes
// on virtio-scsi there, not SATA: cloud kernels (e.g. Debian's
// linux-image-cloud-amd64) have no AHCI driver, so a SATA seed is
// invisible and cloud-init never runs (found live with the Debian 12
// genericcloud image). SATA is the fallback when all SCSI slots are taken.
func cloudInitSlotFor(cfg *api.VMConfig) string {
	if machineIsI440(cfg.Machine) {
		if _, taken := cfg.Disks[cloudInitSlot]; !taken {
			return cloudInitSlot
		}
		if s := nextFreeSlot(cfg.Disks, "ide"); s != "" {
			return s
		}
	}
	if s := nextFreeSlot(cfg.Disks, "scsi"); s != "" {
		return s
	}
	return nextFreeSlot(cfg.Disks, "sata")
}

type cloudInitData struct {
	UserData    string
	MetaData    string
	NetworkData string
}

// cloudInitFiles builds the three NoCloud documents.
func (m *Module) cloudInitFiles(ctx context.Context, cfg *api.VMConfig) (cloudInitData, error) {
	ci := cfg.CloudInit
	var out cloudInitData
	read := func(volid string) (string, error) {
		if volid == "" {
			return "", nil
		}
		if m.Storage == nil {
			return "", api.Unavailable("storage manager not available to read snippet %s", volid)
		}
		p, _, err := m.Storage.Path(ctx, volid)
		if err != nil {
			return "", err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	var err error
	if out.MetaData, err = read(ci.MetaData); err != nil {
		return out, err
	}
	if out.MetaData == "" {
		out.MetaData = fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", cloudInitInstanceID(cfg), cfg.Name)
	}
	if out.UserData, err = read(ci.UserData); err != nil {
		return out, err
	}
	if out.UserData == "" {
		out.UserData = renderUserData(cfg)
	}
	if out.NetworkData, err = read(ci.NetworkData); err != nil {
		return out, err
	}
	if out.NetworkData == "" {
		out.NetworkData = renderNetworkData(cfg)
	}
	return out, nil
}

// cloudInitInstanceID changes when the config changes, so the guest
// re-runs the per-instance modules after a reconfiguration.
func cloudInitInstanceID(cfg *api.VMConfig) string {
	b, _ := json.Marshal(cfg.CloudInit)
	h := sha256.Sum256(append([]byte(cfg.Name+"/"), b...))
	return "archmox-" + cfg.VMID.String() + "-" + hex.EncodeToString(h[:6])
}

func yamlQuote(s string) string {
	b, _ := json.Marshal(s) // JSON strings are valid YAML double-quoted scalars
	return string(b)
}

func renderUserData(cfg *api.VMConfig) string {
	ci := cfg.CloudInit
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	fmt.Fprintf(&b, "hostname: %s\n", yamlQuote(cfg.Name))
	b.WriteString("manage_etc_hosts: true\n")
	if ci.SearchDomain != "" {
		fmt.Fprintf(&b, "fqdn: %s\n", yamlQuote(cfg.Name+"."+ci.SearchDomain))
	}
	if ci.User != "" {
		fmt.Fprintf(&b, "user: %s\n", yamlQuote(ci.User))
	}
	if ci.Password != "" {
		fmt.Fprintf(&b, "password: %s\n", yamlQuote(ci.Password))
		b.WriteString("chpasswd:\n  expire: false\n")
	}
	if len(ci.SSHKeys) > 0 {
		b.WriteString("ssh_authorized_keys:\n")
		for _, k := range ci.SSHKeys {
			fmt.Fprintf(&b, "  - %s\n", yamlQuote(strings.TrimSpace(k)))
		}
		b.WriteString("ssh_pwauth: false\n")
	} else if ci.Password != "" {
		b.WriteString("ssh_pwauth: true\n")
	}
	if ci.Upgrade {
		b.WriteString("package_upgrade: true\n")
	}
	return b.String()
}

// renderNetworkData writes a network-config v1 document: one entry per
// NIC with an ipconfig; NICs without one use DHCP.
func renderNetworkData(cfg *api.VMConfig) string {
	ci := cfg.CloudInit
	var b strings.Builder
	b.WriteString("version: 1\nconfig:\n")
	idx := 0
	for _, slot := range SortedNetSlots(cfg.Nets) {
		n := cfg.Nets[slot]
		ipc := ci.IPConfig[slot]
		fmt.Fprintf(&b, "  - type: physical\n    name: eth%d\n    mac_address: %s\n    subnets:\n", idx, yamlQuote(strings.ToLower(n.MAC)))
		idx++
		if ipc.IP == "" && ipc.IP6 == "" {
			ipc.IP = "dhcp"
		}
		switch {
		case ipc.IP == "dhcp":
			b.WriteString("      - type: dhcp\n")
		case ipc.IP != "":
			fmt.Fprintf(&b, "      - type: static\n        address: %s\n", yamlQuote(ipc.IP))
			if ipc.GW != "" {
				fmt.Fprintf(&b, "        gateway: %s\n", yamlQuote(ipc.GW))
			}
		}
		switch {
		case ipc.IP6 == "dhcp":
			b.WriteString("      - type: dhcp6\n")
		case ipc.IP6 == "auto":
			b.WriteString("      - type: ipv6_slaac\n")
		case ipc.IP6 != "":
			fmt.Fprintf(&b, "      - type: static6\n        address: %s\n", yamlQuote(ipc.IP6))
			if ipc.GW6 != "" {
				fmt.Fprintf(&b, "        gateway: %s\n", yamlQuote(ipc.GW6))
			}
		}
	}
	if ci.Nameserver != "" || ci.SearchDomain != "" {
		b.WriteString("  - type: nameserver\n")
		if ci.Nameserver != "" {
			b.WriteString("    address:\n")
			for _, ns := range strings.Fields(strings.ReplaceAll(ci.Nameserver, ",", " ")) {
				fmt.Fprintf(&b, "      - %s\n", yamlQuote(ns))
			}
		}
		if ci.SearchDomain != "" {
			fmt.Fprintf(&b, "    search:\n      - %s\n", yamlQuote(ci.SearchDomain))
		}
	}
	return b.String()
}

// buildISO writes a NoCloud ISO9660 image (label cidata, Rock Ridge names).
func buildISO(d cloudInitData) ([]byte, error) {
	return writeISO("cidata", map[string][]byte{
		"user-data":      []byte(d.UserData),
		"meta-data":      []byte(d.MetaData),
		"network-config": []byte(d.NetworkData),
	})
}

// cloudInitDiskSlot finds the slot carrying the cloud-init ISO.
func cloudInitDiskSlot(cfg *api.VMConfig) (string, bool) {
	for slot, d := range cfg.Disks {
		if d.Media == "cdrom" && strings.Contains(d.Volume, "-cloudinit.") {
			return slot, true
		}
	}
	return "", false
}

// ensureCloudInit (re)generates the ISO when the inputs changed (or
// always, with force) and attaches it to the config. It reports whether a
// new ISO was written. The caller stores cfg.
func (m *Module) ensureCloudInit(ctx context.Context, cfg *api.VMConfig, force bool) (bool, error) {
	if cfg.CloudInit == nil {
		return false, nil
	}
	if m.Storage == nil {
		return false, api.Unavailable("storage manager not available: cannot write the cloud-init ISO")
	}
	data, err := m.cloudInitFiles(ctx, cfg)
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256([]byte(data.UserData + "\x00" + data.MetaData + "\x00" + data.NetworkData))
	hash := hex.EncodeToString(sum[:])
	slot, have := cloudInitDiskSlot(cfg)
	if !force && have {
		if e, err := m.deps.Store.Get(ctx, keyCloudInit(cfg.VMID)); err == nil {
			var doc struct {
				Hash string `json:"hash"`
			}
			if json.Unmarshal(e.Value, &doc) == nil && doc.Hash == hash {
				return false, nil
			}
		}
	}
	iso, err := buildISO(data)
	if err != nil {
		return false, err
	}
	// target volume: the existing one, or a new one on the first disk's storage
	var volid string
	if have {
		volid = cfg.Disks[slot].Volume
	} else {
		storageID := m.firstImageStorage(cfg)
		if storageID == "" {
			return false, api.BadRequest("cloud-init needs a disk on an archmox storage to place its ISO")
		}
		name := "vm-" + cfg.VMID.String() + "-cloudinit.raw" // dir storages accept only qcow2/raw/vmdk image names
		volid, err = m.Storage.Alloc(ctx, storageID, cfg.VMID, name, int64(len(iso)), "raw")
		if api.IsCode(err, api.CodeConflict) {
			// The name is deterministic and owned by this VMID: a seed left
			// behind (e.g. by an earlier guest with this id) is reused and
			// overwritten below instead of starting without cloud-init.
			volid, err = storageID+":"+cfg.VMID.String()+"/"+name, nil
		}
		if err != nil {
			return false, err
		}
		slot = cloudInitSlotFor(cfg)
		if slot == "" {
			return false, api.BadRequest("no free CD-ROM slot for the cloud-init ISO")
		}
		if cfg.Disks == nil {
			cfg.Disks = map[string]api.DiskConfig{}
		}
		cfg.Disks[slot] = api.DiskConfig{Volume: volid, Media: "cdrom", Format: "raw"}
	}
	path, _, err := m.Storage.Path(ctx, volid)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(path, iso, 0o644); err != nil {
		return false, err
	}
	b, _ := json.Marshal(map[string]string{"hash": hash})
	if _, err := m.deps.Store.Put(ctx, keyCloudInit(cfg.VMID), b, store.AnyRevision); err != nil {
		return false, err
	}
	return true, nil
}

func (m *Module) firstImageStorage(cfg *api.VMConfig) string {
	for _, slot := range SortedDiskSlots(cfg.Disks) {
		d := cfg.Disks[slot]
		if d.Media == "cdrom" {
			continue
		}
		if v, err := api.ParseVolID(d.Volume); err == nil && v.Storage != api.PathStorage {
			return v.Storage
		}
		if st, _, ok := parseAllocVolume(d.Volume); ok {
			return st
		}
	}
	return ""
}

func (m *Module) hCloudInitRegen(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		return nil, err
	}
	if cfg.CloudInit == nil {
		return nil, api.Conflict("VM %d has no cloud-init configuration", cfg.VMID)
	}
	return m.startTask(r, "qmcloudinit", cfg.VMID, api.LockDisk, func(ctx context.Context, log tasks.Logger) error {
		cfg, rev, err := m.loadConfig(ctx, cfg.VMID)
		if err != nil {
			return err
		}
		if _, err := m.ensureCloudInit(ctx, cfg, true); err != nil {
			return err
		}
		if _, err := m.define(ctx, cfg); err != nil {
			return err
		}
		if _, err := m.saveConfig(ctx, cfg, rev); err != nil {
			return err
		}
		log.Printf("cloud-init ISO regenerated")
		return nil
	})
}

func (m *Module) hCloudInitDump(r *server.Request) (any, error) {
	cfg, _, err := m.vmFromRequest(r)
	if err != nil {
		http.Error(r.W, api.AsError(err).Detail, api.AsError(err).Status)
		return nil, err
	}
	if cfg.CloudInit == nil {
		http.Error(r.W, "no cloud-init configuration", http.StatusNotFound)
		return nil, nil
	}
	data, err := m.cloudInitFiles(r.Context(), cfg)
	if err != nil {
		http.Error(r.W, api.AsError(err).Detail, api.AsError(err).Status)
		return nil, err
	}
	var body string
	switch r.HTTP.URL.Query().Get("type") {
	case "user":
		body = data.UserData
	case "network":
		body = data.NetworkData
	case "meta":
		body = data.MetaData
	default:
		http.Error(r.W, "type must be user, network or meta", http.StatusBadRequest)
		return nil, nil
	}
	r.W.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = r.W.Write([]byte(body))
	return nil, nil
}
