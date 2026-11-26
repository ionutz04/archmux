// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

// Store keys owned by the vm module under /guests/qemu/<vmid>/ in addition
// to the contract keys (config, pending, basexml, snapshots/<name>):
//
//	/guests/qemu/<vmid>/cloudinit   {"hash": "<sha256 of the generated ISO input>"}
func keyCloudInit(vmid api.VMID) string { return fmt.Sprintf("/guests/qemu/%d/cloudinit", vmid) }

// pendingDoc is the content of /guests/qemu/<vmid>/pending: for every
// config key that differs between the running guest and the desired
// config, the value the running guest still uses (null when the key was
// added). The desired value is the one in /config.
type pendingDoc struct {
	Live map[string]json.RawMessage `json:"live"`
}

func digestOf(rev uint64) string { return strconv.FormatUint(rev, 16) }

func (m *Module) loadConfig(ctx context.Context, vmid api.VMID) (*api.VMConfig, uint64, error) {
	e, err := m.deps.Store.Get(ctx, store.KeyVM(int(vmid)))
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return nil, 0, api.NotFound("VM %d not found", vmid)
		}
		return nil, 0, err
	}
	var cfg api.VMConfig
	if err := json.Unmarshal(e.Value, &cfg); err != nil {
		return nil, 0, fmt.Errorf("config of VM %d: %w", vmid, err)
	}
	cfg.Digest = digestOf(e.Revision)
	return &cfg, e.Revision, nil
}

// saveConfig writes cfg with CAS on rev (store.AnyRevision to skip) and
// returns the new revision.
func (m *Module) saveConfig(ctx context.Context, cfg *api.VMConfig, rev uint64) (uint64, error) {
	c := *cfg
	c.Digest = ""
	b, err := json.Marshal(&c)
	if err != nil {
		return 0, err
	}
	nrev, err := m.deps.Store.Put(ctx, store.KeyVM(int(cfg.VMID)), b, rev)
	if err != nil {
		return 0, err
	}
	cfg.Digest = digestOf(nrev)
	return nrev, nil
}

func (m *Module) loadBase(ctx context.Context, vmid api.VMID) (string, error) {
	e, err := m.deps.Store.Get(ctx, store.KeyVMBaseXML(int(vmid)))
	if err != nil {
		return "", err
	}
	var s string
	if err := json.Unmarshal(e.Value, &s); err != nil {
		return "", err
	}
	return s, nil
}

func (m *Module) saveBase(ctx context.Context, vmid api.VMID, xml string) error {
	b, _ := json.Marshal(xml)
	_, err := m.deps.Store.Put(ctx, store.KeyVMBaseXML(int(vmid)), b, store.AnyRevision)
	return err
}

func (m *Module) loadPending(ctx context.Context, vmid api.VMID) (*pendingDoc, error) {
	e, err := m.deps.Store.Get(ctx, store.KeyVMPending(int(vmid)))
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return &pendingDoc{Live: map[string]json.RawMessage{}}, nil
		}
		return nil, err
	}
	var p pendingDoc
	if err := json.Unmarshal(e.Value, &p); err != nil {
		return nil, err
	}
	if p.Live == nil {
		p.Live = map[string]json.RawMessage{}
	}
	return &p, nil
}

func (m *Module) savePending(ctx context.Context, vmid api.VMID, p *pendingDoc) error {
	key := store.KeyVMPending(int(vmid))
	if p == nil || len(p.Live) == 0 {
		err := m.deps.Store.Delete(ctx, key, store.AnyRevision)
		if err != nil && api.IsCode(err, api.CodeNotFound) {
			return nil
		}
		return err
	}
	b, _ := json.Marshal(p)
	_, err := m.deps.Store.Put(ctx, key, b, store.AnyRevision)
	return err
}

// deleteGuestKeys removes every store document of a guest.
func (m *Module) deleteGuestKeys(ctx context.Context, vmid api.VMID) error {
	prefix := fmt.Sprintf("/guests/qemu/%d/", vmid)
	entries, err := m.deps.Store.List(ctx, prefix)
	if err != nil {
		return err
	}
	var ops []store.Op
	for _, e := range entries {
		ops = append(ops, store.Op{Key: e.Key, ExpectRev: store.AnyRevision})
	}
	if len(ops) == 0 {
		return nil
	}
	_, err = m.deps.Store.Txn(ctx, ops)
	return err
}

// listConfigs returns the VM configs of this node (all nodes when node == "").
func (m *Module) listConfigs(ctx context.Context, node string) ([]*api.VMConfig, error) {
	entries, err := m.deps.Store.List(ctx, "/guests/qemu/")
	if err != nil {
		return nil, err
	}
	var out []*api.VMConfig
	for _, e := range entries {
		if !strings.HasSuffix(e.Key, "/config") {
			continue
		}
		var cfg api.VMConfig
		if err := json.Unmarshal(e.Value, &cfg); err != nil {
			continue
		}
		if node != "" && cfg.Node != node {
			continue
		}
		cfg.Digest = digestOf(e.Revision)
		out = append(out, &cfg)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VMID < out[j].VMID })
	return out, nil
}

// vmidByDomain finds the VM whose libvirt domain has that name.
func (m *Module) vmidByDomain(ctx context.Context, name string) (api.VMID, bool) {
	cfgs, err := m.listConfigs(ctx, "")
	if err != nil {
		return 0, false
	}
	for _, c := range cfgs {
		if c.Libvirt.DomainName == name {
			return c.VMID, true
		}
	}
	return 0, false
}

// ---------------------------------------------------------------- VMID allocation

// allocVMID reserves a VMID through the cluster service, or directly in
// the store with the same key layout when the cluster module is absent.
func (m *Module) allocVMID(ctx context.Context, want api.VMID, name string) (api.VMID, error) {
	if m.Cluster != nil {
		return m.Cluster.AllocVMID(ctx, want, api.GuestQEMU, name, m.deps.Node)
	}
	try := func(v api.VMID) error {
		b, _ := json.Marshal(api.GuestIndexEntry{VMID: v, Type: api.GuestQEMU, Node: m.deps.Node, Name: name})
		_, err := m.deps.Store.Put(ctx, store.KeyVMIDIndex(int(v)), b, store.MustNotExist)
		return err
	}
	if want != 0 {
		if err := try(want); err != nil {
			if api.IsCode(err, api.CodeConflict) {
				return 0, api.Conflict("VMID %d is already in use", want)
			}
			return 0, err
		}
		return want, nil
	}
	lo, hi := m.deps.Config.Node.VMIDRange[0], m.deps.Config.Node.VMIDRange[1]
	for v := lo; v <= hi; v++ {
		err := try(api.VMID(v))
		if err == nil {
			return api.VMID(v), nil
		}
		if !api.IsCode(err, api.CodeConflict) {
			return 0, err
		}
	}
	return 0, api.Conflict("no free VMID in range %d..%d", lo, hi)
}

func (m *Module) releaseVMID(ctx context.Context, vmid api.VMID) error {
	if m.Cluster != nil {
		return m.Cluster.ReleaseVMID(ctx, vmid)
	}
	err := m.deps.Store.Delete(ctx, store.KeyVMIDIndex(int(vmid)), store.AnyRevision)
	if err != nil && api.IsCode(err, api.CodeNotFound) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------- dotted keys

// Config keys used by pending changes and apply diffs are dotted paths of
// at most two levels: "name", "memory.size", "disks.virtio0", "nets.net0".
// Anything below the second level (a disk's cache) is part of its slot's
// value.

// toMap converts a config to its generic JSON form.
func toMap(cfg *api.VMConfig) map[string]any {
	b, _ := json.Marshal(cfg)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func fromMap(m map[string]any) (*api.VMConfig, error) {
	b, _ := json.Marshal(m)
	var cfg api.VMConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, api.BadRequest("invalid config: %v", err)
	}
	return &cfg, nil
}

func getKey(m map[string]any, key string) (any, bool) {
	parts := strings.SplitN(key, ".", 2)
	v, ok := m[parts[0]]
	if !ok || len(parts) == 1 {
		return v, ok
	}
	sub, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	v, ok = sub[parts[1]]
	return v, ok
}

func setKey(m map[string]any, key string, v any) {
	parts := strings.SplitN(key, ".", 2)
	if len(parts) == 1 {
		m[key] = v
		return
	}
	sub, ok := m[parts[0]].(map[string]any)
	if !ok {
		sub = map[string]any{}
		m[parts[0]] = sub
	}
	sub[parts[1]] = v
}

func delKey(m map[string]any, key string) {
	parts := strings.SplitN(key, ".", 2)
	if len(parts) == 1 {
		delete(m, key)
		return
	}
	if sub, ok := m[parts[0]].(map[string]any); ok {
		delete(sub, parts[1])
	}
}

// groupedKeys are the top-level objects whose children are tracked
// individually; everything else is compared as a whole top-level key.
var groupedKeys = map[string]bool{"cpu": true, "memory": true, "disks": true, "nets": true, "display": true, "agent": true, "boot": true, "serials": true}

// readOnlyKeys cannot be set through PUT config.
var readOnlyKeys = map[string]bool{"vmid": true, "node": true, "lock": true, "libvirt": true, "managed_by": true, "digest": true}

// diffKeys lists the dotted keys whose JSON value differs between a and b.
func diffKeys(a, b map[string]any) []string {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	var out []string
	for k := range keys {
		if readOnlyKeys[k] {
			continue
		}
		if !groupedKeys[k] {
			if !jsonEqual(a[k], b[k]) {
				out = append(out, k)
			}
			continue
		}
		sa, _ := a[k].(map[string]any)
		sb, _ := b[k].(map[string]any)
		subs := map[string]bool{}
		for s := range sa {
			subs[s] = true
		}
		for s := range sb {
			subs[s] = true
		}
		for s := range subs {
			if !jsonEqual(sa[s], sb[s]) {
				out = append(out, k+"."+s)
			}
		}
	}
	sort.Strings(out)
	return out
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

// ---------------------------------------------------------------- validation

var (
	vmNameRe  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,61}[A-Za-z0-9])?$`)
	macRe     = regexp.MustCompile(`^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`)
	snapNameR = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,39}$`)
)

func validateConfig(cfg *api.VMConfig) error {
	f := map[string]string{}
	if cfg.Name != "" && !vmNameRe.MatchString(cfg.Name) {
		f["name"] = "must be a DNS-like name"
	}
	if cfg.Memory.SizeMiB < 16 {
		f["memory.size"] = "at least 16 MiB"
	}
	if cfg.Memory.Balloon < 0 || cfg.Memory.Balloon > cfg.Memory.SizeMiB {
		f["memory.balloon"] = "must be between 0 and memory.size"
	}
	if cfg.CPU.Cores < 1 {
		f["cpu.cores"] = "at least 1"
	}
	if cfg.CPU.Sockets < 1 {
		f["cpu.sockets"] = "at least 1"
	}
	if cfg.CPU.Limit < 0 {
		f["cpu.limit"] = "must be >= 0"
	}
	switch cfg.BIOS {
	case "", "seabios", "ovmf":
	default:
		f["bios"] = "seabios or ovmf"
	}
	if cfg.SecureBoot && cfg.BIOS != "ovmf" {
		f["secureboot"] = "requires bios ovmf"
	}
	switch cfg.OSType {
	case "", "l26", "l24", "win10", "win11", "win8", "wxp", "other":
	default:
		f["ostype"] = "l26, win10, win11 or other"
	}
	switch cfg.Display.Type {
	case "", "std", "virtio", "qxl", "serial0", "none", "cirrus":
	default:
		f["display.type"] = "std, virtio, qxl, serial0 or none"
	}
	devs := map[string]string{}
	for slot, d := range cfg.Disks {
		bus, _, err := SplitDiskSlot(slot)
		if err != nil {
			f["disks."+slot] = err.Error()
			continue
		}
		if bus == "unused" {
			continue
		}
		dev, _, _ := SlotTarget(slot)
		if other, dup := devs[dev]; dup {
			f["disks."+slot] = "conflicts with " + other + " (both map to target " + dev + ")"
		}
		devs[dev] = slot
		if d.Volume == "" {
			f["disks."+slot+".volume"] = "required"
		}
		switch d.Media {
		case "", "disk", "cdrom":
		default:
			f["disks."+slot+".media"] = "disk or cdrom"
		}
		if d.Media == "cdrom" && bus == "virtio" {
			f["disks."+slot] = "cdrom is not supported on the virtio bus"
		}
		if bus == "ide" && !machineIsI440(cfg.Machine) {
			f["disks."+slot] = "q35 machines have no IDE controller; use a sata or scsi slot"
		}
		switch d.Cache {
		case "", "none", "writeback", "writethrough", "directsync", "unsafe":
		default:
			f["disks."+slot+".cache"] = "invalid cache mode"
		}
		switch d.AIO {
		case "", "native", "io_uring", "threads":
		default:
			f["disks."+slot+".aio"] = "native, io_uring or threads"
		}
		switch d.Format {
		case "", "raw", "qcow2", "vmdk":
		default:
			f["disks."+slot+".format"] = "raw, qcow2 or vmdk"
		}
	}
	for slot, n := range cfg.Nets {
		if _, err := NetSlotIndex(slot); err != nil {
			f["nets."+slot] = err.Error()
			continue
		}
		if n.Network == "" {
			f["nets."+slot+".network"] = "required"
		}
		switch n.Model {
		case "", "virtio", "e1000", "e1000e", "vmxnet3", "rtl8139":
		default:
			f["nets."+slot+".model"] = "virtio, e1000, e1000e, vmxnet3 or rtl8139"
		}
		if n.MAC != "" && !macRe.MatchString(n.MAC) {
			f["nets."+slot+".mac"] = "invalid MAC address"
		}
		if n.VLAN < 0 || n.VLAN > 4094 {
			f["nets."+slot+".tag"] = "1..4094"
		}
	}
	for s, mode := range cfg.Serials {
		if !serialRe.MatchString(s) {
			f["serials."+s] = "serial0..serial3"
		}
		if mode != "pty" && mode != "socket" {
			f["serials."+s] = "pty or socket"
		}
	}
	for _, b := range cfg.Boot.Order {
		_, isDisk := cfg.Disks[b]
		_, isNet := cfg.Nets[b]
		if !isDisk && !isNet {
			f["boot.order"] = "unknown device " + b
		}
	}
	if cfg.TPM != nil {
		switch cfg.TPM.Version {
		case "", "2.0", "1.2":
		default:
			f["tpm.version"] = "2.0 or 1.2"
		}
	}
	if len(f) > 0 {
		return api.Validation(f)
	}
	return nil
}

// applyDefaults fills what create leaves empty.
func applyDefaults(cfg *api.VMConfig) {
	if cfg.CPU.Sockets == 0 {
		cfg.CPU.Sockets = 1
	}
	if cfg.CPU.Cores == 0 {
		cfg.CPU.Cores = 1
	}
	if cfg.CPU.Type == "" {
		cfg.CPU.Type = "host"
	}
	if cfg.Memory.SizeMiB == 0 {
		cfg.Memory.SizeMiB = 512
	}
	if cfg.OSType == "" {
		cfg.OSType = "l26"
	}
	if cfg.BIOS == "" {
		cfg.BIOS = "seabios"
	}
	if cfg.Display.Type == "" {
		cfg.Display.Type = "std"
	}
	if cfg.Display.VNCListen == "" && cfg.Display.Type != "none" && cfg.Display.Type != "serial0" {
		cfg.Display.VNCListen = "socket"
	}
	for slot, n := range cfg.Nets {
		if n.Model == "" {
			n.Model = "virtio"
		}
		if n.MAC == "" {
			n.MAC = randomMAC()
		}
		n.MAC = strings.ToLower(n.MAC)
		cfg.Nets[slot] = n
	}
	for slot, d := range cfg.Disks {
		if d.Media == "" && strings.HasSuffix(strings.ToLower(d.Volume), ".iso") {
			d.Media = "cdrom"
		}
		cfg.Disks[slot] = d
	}
}

// randomMAC returns a locally administered unicast MAC in the QEMU OUI.
func randomMAC() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2])
}

func randomUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func sortStrings(s []string) { sort.Strings(s) }
