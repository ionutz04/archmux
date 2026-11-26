// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"archmox.dev/archmox/internal/api"
)

func baseCfg() *api.VMConfig {
	return &api.VMConfig{
		VMID: 9001, Name: "amx-test-9001", Node: "n1", OSType: "l26", Machine: "pc-q35-11.1", BIOS: "seabios",
		CPU: api.CPUConfig{Sockets: 1, Cores: 2, Type: "host"}, Memory: api.MemoryConfig{SizeMiB: 1024},
		Disks:   map[string]api.DiskConfig{"virtio0": {Volume: "local:9001/vm-9001-disk-0.qcow2", Format: "qcow2", SizeB: 1 << 30}, "sata0": {Volume: "local:9001/vm-9001-cloudinit.iso", Media: "cdrom"}},
		Nets:    map[string]api.NICConfig{"net0": {Model: "virtio", MAC: "52:54:00:00:00:01", Network: "amxtest0"}},
		Display: api.DisplayConfig{Type: "std", VNCListen: "socket"}, Agent: api.AgentConfig{Enabled: true},
		Libvirt: api.LibvirtBinding{DomainName: "vm-9001", UUID: "u"},
	}
}

func TestApplyPatchAndDiff(t *testing.T) {
	cur := baseCfg()
	patch := map[string]json.RawMessage{
		"memory": json.RawMessage(`{"size": 2048}`),
		"disks":  json.RawMessage(`{"virtio1": {"volume": "local:8"}}`),
		"nets":   json.RawMessage(`{"net0": {"model": "virtio", "mac": "52:54:00:00:00:01", "network": "amxtest0", "link_down": true}}`),
		"name":   json.RawMessage(`"renamed"`),
	}
	desired, err := applyPatch(cur, patch, []string{"disks.sata0", "agent"})
	if err != nil {
		t.Fatal(err)
	}
	if desired.Memory.SizeMiB != 2048 || desired.Memory.Balloon != cur.Memory.Balloon || desired.CPU != cur.CPU {
		t.Errorf("partial merge wrong: %+v", desired.Memory)
	}
	if _, ok := desired.Disks["sata0"]; ok {
		t.Error("sata0 not deleted")
	}
	if desired.Disks["virtio0"] != cur.Disks["virtio0"] || desired.Disks["virtio1"].Volume != "local:8" {
		t.Errorf("disks: %+v", desired.Disks)
	}
	if desired.Agent.Enabled {
		t.Error("agent not deleted (zeroed)")
	}
	keys := diffKeys(toMap(cur), toMap(desired))
	want := []string{"agent.enabled", "disks.sata0", "disks.virtio1", "memory.size", "name", "nets.net0"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("diff keys %v, want %v", keys, want)
	}
	// classification for a running guest
	cases := map[string]liveKind{"agent.enabled": liveNo, "disks.sata0": liveNo, "disks.virtio1": liveDevice, "memory.size": liveNo, "name": liveMetadata, "nets.net0": liveDevice, "memory.balloon": liveBalloon}
	for k, want := range cases {
		if got := classifyKey(k, cur, desired); got != want {
			t.Errorf("%s: kind %d want %d", k, got, want)
		}
	}
	// unknown fields are rejected
	if _, err := applyPatch(cur, map[string]json.RawMessage{"bogus": json.RawMessage(`1`)}, nil); err == nil {
		t.Error("unknown field accepted")
	}
	// read-only keys cannot be deleted
	if _, err := applyPatch(cur, nil, []string{"vmid"}); err == nil {
		t.Error("delete vmid accepted")
	}
}

func TestLiveViewAndPending(t *testing.T) {
	desired := baseCfg()
	desired.Memory.SizeMiB = 4096
	desired.Disks["scsi0"] = api.DiskConfig{Volume: "local:9001/vm-9001-disk-1.qcow2"}
	p := &pendingDoc{Live: map[string]json.RawMessage{
		"memory.size": json.RawMessage(`1024`),
		"disks.scsi0": json.RawMessage(`null`),
		"disks.sata0": json.RawMessage(`{"volume":"local:9001/vm-9001-cloudinit.iso","media":"cdrom"}`),
	}}
	delete(desired.Disks, "ide2")
	live, err := liveView(desired, p)
	if err != nil {
		t.Fatal(err)
	}
	if live.Memory.SizeMiB != 1024 {
		t.Errorf("live memory %d", live.Memory.SizeMiB)
	}
	if _, ok := live.Disks["scsi0"]; ok {
		t.Error("scsi0 should not be in the live view")
	}
	if live.Disks["sata0"].Media != "cdrom" {
		t.Error("sata0 should be back in the live view")
	}
	if desired.Memory.SizeMiB != 4096 {
		t.Error("liveView modified the desired config")
	}
}

func TestValidateConfig(t *testing.T) {
	cfg := baseCfg()
	if err := validateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	bad := baseCfg()
	bad.Disks["sata0"] = api.DiskConfig{Volume: "x:1"}
	bad.Disks["scsi0"] = api.DiskConfig{Volume: "x:1"}
	bad.Nets["net1"] = api.NICConfig{Model: "foo", Network: "n", MAC: "zz"}
	bad.Memory.SizeMiB = 1
	bad.Boot.Order = []string{"virtio9"}
	err := validateConfig(bad)
	if err == nil {
		t.Fatal("expected validation error")
	}
	e := api.AsError(err)
	for _, k := range []string{"nets.net1.model", "nets.net1.mac", "memory.size", "boot.order"} {
		if _, ok := e.Fields[k]; !ok {
			t.Errorf("missing field error %s: %v", k, e.Fields)
		}
	}
	// scsi0 and sata0 both map to sda; map order decides which one is reported
	if !strings.Contains(e.Fields["disks.scsi0"]+e.Fields["disks.sata0"], "conflicts with") {
		t.Errorf("target collision not reported: %v", e.Fields)
	}
	d := baseCfg()
	d.Nets["net1"] = api.NICConfig{Network: "amxtest0"}
	applyDefaults(d)
	if n := d.Nets["net1"]; n.Model != "virtio" || !macRe.MatchString(n.MAC) || !strings.HasPrefix(n.MAC, "52:54:00:") {
		t.Errorf("defaults: %+v", n)
	}
}

func TestAllocVolume(t *testing.T) {
	st, size, ok := parseAllocVolume("local:32")
	if !ok || st != "local" || size != 32<<30 {
		t.Errorf("local:32 -> %s %d %v", st, size, ok)
	}
	if _, size, ok := parseAllocVolume("local:512M"); !ok || size != 512<<20 {
		t.Errorf("512M -> %d %v", size, ok)
	}
	if _, _, ok := parseAllocVolume("local:9001/vm-9001-disk-0.qcow2"); ok {
		t.Error("volid taken as size")
	}
	if n, delta, err := parseSize("+10G"); err != nil || !delta || n != 10<<30 {
		t.Errorf("+10G: %d %v %v", n, delta, err)
	}
	if _, _, err := parseSize("-1G"); err == nil {
		t.Error("negative size accepted")
	}
}

func TestConsoleTickets(t *testing.T) {
	ts := newTicketStore()
	tk := ts.issue("vnc", 9001, "root@pam")
	if err := ts.redeem(tk, "vnc", 9001, "root@pam"); err != nil {
		t.Fatal(err)
	}
	if err := ts.redeem(tk, "vnc", 9001, "root@pam"); err == nil {
		t.Error("ticket reused")
	}
	tk = ts.issue("vnc", 9001, "root@pam")
	if err := ts.redeem(tk, "vnc", 9002, "root@pam"); err == nil {
		t.Error("ticket accepted for another vm")
	}
	if err := ts.redeem(tk, "vnc", 9001, "other@pam"); err == nil {
		t.Error("ticket accepted for another user")
	}
	if err := ts.redeem(tk, "term-serial0", 9001, "root@pam"); err == nil {
		t.Error("ticket accepted for another console kind")
	}
	if err := ts.redeem(tk+"x", "vnc", 9001, "root@pam"); err == nil {
		t.Error("tampered ticket accepted")
	}
	// expiry
	old := ts.issue("vnc", 9001, "root@pam")
	parts := strings.Split(old, ":")
	parts[3] = "1"
	body := strings.Join(parts[:5], ":")
	expired := body + ":" + ts.sign(body, "root@pam")
	if err := ts.redeem(expired, "vnc", 9001, "root@pam"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired ticket: %v", err)
	}
	_ = time.Now()
}

func TestGuestStatusMapping(t *testing.T) {
	if guestStatus(1) != api.StatusRunning || guestStatus(3) != api.StatusPaused || guestStatus(5) != api.StatusStopped || guestStatus(0) != api.StatusUnknown {
		t.Error("state mapping")
	}
}

// Re-applying the object that created a VM ("virtio0: <storage>:0" with
// import_from, or "<storage>:<GiB>") must be a no-op, not a new allocation
// ("disks.virtio0: size must be > 0", found live on the second Ansible run).
func TestReconcileKeepsAllocatedSlots(t *testing.T) {
	cur := &api.VMConfig{VMID: 9010, Name: "amxtest-ans1", OSType: "l26", Machine: "pc-q35-11.1",
		CPU: api.CPUConfig{Sockets: 1, Cores: 2, Type: "host"}, Memory: api.MemoryConfig{SizeMiB: 2048},
		Disks: map[string]api.DiskConfig{
			"virtio0": {Volume: "amxtest2:9010/vm-9010-disk-0.qcow2", Format: "qcow2", SizeB: 3 << 30, Discard: true},
			"scsi0":   {Volume: "amxtest2:9010/vm-9010-cloudinit.raw", Media: "cdrom", Format: "raw"},
		},
		Nets: map[string]api.NICConfig{"net0": {Model: "virtio", MAC: "52:54:00:38:94:3b", Network: "amxtest3"}}}
	applyDefaults(cur)
	r := &reconciler{m: &Module{}}
	raw := map[string]json.RawMessage{"name": json.RawMessage(`"amxtest-ans1"`), "disks": json.RawMessage(`{"virtio0":{"volume":"amxtest2:0","discard":true}}`),
		"nets": json.RawMessage(`{"net0":{"model":"virtio","network":"amxtest3"}}`)}
	fields, _, err := r.diff(cur, desiredVM{vmid: 9010, raw: raw})
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != 0 {
		t.Fatalf("re-apply must be a no-op, got %v", fields)
	}
	// A new slot still allocates.
	raw["disks"] = json.RawMessage(`{"virtio1":{"volume":"amxtest2:1"}}`)
	fields, _, _ = r.diff(cur, desiredVM{vmid: 9010, raw: raw})
	if _, ok := fields["disks.virtio1.volume"]; !ok && len(fields) == 0 {
		t.Fatalf("new slot not planned: %v", fields)
	}
}
