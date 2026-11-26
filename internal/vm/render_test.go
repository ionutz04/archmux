// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/network"
)

func loadFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// testEnv resolves "teststore:<file>" to /var/lib/archmox-test/<file> and
// every network to a libvirt network of the same name.
func testEnv() *renderEnv {
	return &renderEnv{
		Node: "testnode",
		DiskSource: func(volid string) (string, string, bool, error) {
			v, err := api.ParseVolID(volid)
			if err != nil {
				return "", "", false, err
			}
			return "/var/lib/archmox-test/" + v.Name, guessFormat(v.Name, false), false, nil
		},
		NIC: func(id string) (network.Attachment, error) {
			return network.Attachment{Kind: "network", LibvirtNetwork: id, Bridge: "virbr-" + id}, nil
		},
	}
}

// TestGoldenRoundTrip: generate(parse(X), base=X) is canonically equal to X
// for every fixture (docs/ARCHITECTURE.md §5.2, WORKPLAN WP-vm acceptance).
func TestGoldenRoundTrip(t *testing.T) {
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".xml") {
			continue
		}
		n++
		t.Run(e.Name(), func(t *testing.T) {
			doc := loadFixture(t, e.Name())
			base, err := ParseXML(doc)
			if err != nil {
				t.Fatal(err)
			}
			cfg, _, err := parseDomain(base)
			if err != nil {
				t.Fatal(err)
			}
			out, err := Merge(base, cfg, testEnv())
			if err != nil {
				t.Fatal(err)
			}
			if got, want := out.Canonical(), base.Canonical(); got != want {
				t.Fatalf("round trip changed the XML:\n--- want\n%s\n--- got\n%s", base.String(), out.String())
			}
			// The pretty serializer must also parse back to the same tree.
			again, err := ParseXML(out.String())
			if err != nil {
				t.Fatal(err)
			}
			if again.Canonical() != base.Canonical() {
				t.Fatal("pretty-printed XML does not parse back to the same tree")
			}
		})
	}
	if n < 2 {
		t.Fatalf("expected at least 2 fixtures, found %d", n)
	}
}

// TestFixturePreservesUnmodeled: the host's ubuntu2204 definition keeps
// virtiofs, memfd, watchdog, rng, controllers and addresses byte-for-byte
// (after canonicalization) through a merge that changes memory and cores.
func TestFixturePreservesUnmodeled(t *testing.T) {
	doc := loadFixture(t, "ubuntu2204.inactive.xml")
	base, _ := ParseXML(doc)
	cfg, notes, err := parseDomain(base)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Memory.SizeMiB = 8192
	cfg.CPU.Cores = 4
	out, err := Merge(base, cfg, testEnv())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"memoryBacking", "devices/filesystem", "devices/watchdog", "devices/rng", "devices/controller", "clock", "pm", "devices/audio", "devices/input"} {
		b, o := base.Path(path), out.Path(path)
		if b == nil || o == nil || b.Canonical() != o.Canonical() {
			t.Errorf("%s changed or lost:\n%s\nvs\n%s", path, b, o)
		}
	}
	if got := len(out.Children("devices")[0].Children("controller")); got != len(base.Child("devices").Children("controller")) {
		t.Errorf("controller count changed")
	}
	if out.Child("memory").Text != "8388608" || out.Child("currentMemory").Text != "8388608" || out.Child("vcpu").Text != "4" {
		t.Errorf("memory/vcpu not updated: %s %s %s", out.Child("memory").Text, out.Child("currentMemory").Text, out.Child("vcpu").Text)
	}
	// addresses of the disk and NIC survive
	if out.Path("devices/disk/address") == nil || out.Path("devices/interface/address") == nil {
		t.Error("device addresses lost")
	}
	joined := strings.Join(notes, "\n")
	for _, want := range []string{"filesystem share /home/ionutz/Nextcloud", "watchdog itco", "rng virtio"} {
		if !strings.Contains(joined, want) {
			t.Errorf("notes missing %q:\n%s", want, joined)
		}
	}
}

func TestParseUbuntu2204(t *testing.T) {
	cfg, _, err := ParseDomainXML(loadFixture(t, "ubuntu2204.inactive.xml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Libvirt.DomainName != "ubuntu2204" || cfg.Name != "ubuntu2204" || cfg.Libvirt.UUID != "b40fabd1-7ac3-48a3-8cf8-481a558605a2" {
		t.Errorf("identity: %+v", cfg.Libvirt)
	}
	if cfg.Memory.SizeMiB != 16384 || !cfg.Memory.Shared || cfg.Memory.Balloon != 0 {
		t.Errorf("memory: %+v", cfg.Memory)
	}
	if cfg.CPU.Sockets != 1 || cfg.CPU.Cores != 8 || cfg.CPU.Type != "host" {
		t.Errorf("cpu: %+v", cfg.CPU)
	}
	if cfg.Machine != "pc-q35-11.1" || cfg.BIOS != "seabios" {
		t.Errorf("machine/bios: %s %s", cfg.Machine, cfg.BIOS)
	}
	d := cfg.Disks["virtio0"]
	if d.Volume != "path:/var/lib/libvirt/images/ubuntu2204.qcow2" || d.Format != "qcow2" || !d.Discard || d.Media != "" {
		t.Errorf("virtio0: %+v", d)
	}
	c := cfg.Disks["sata0"]
	if c.Volume != "path:/var/lib/libvirt/images/ubuntu2204-seed.iso" || c.Media != "cdrom" {
		t.Errorf("sata0: %+v", c)
	}
	n := cfg.Nets["net0"]
	if n.MAC != "52:54:00:27:d7:c8" || n.Network != "default" || n.Model != "virtio" {
		t.Errorf("net0: %+v", n)
	}
	if cfg.Display.VNCListen != "127.0.0.1:5900" || cfg.Display.Type != "std" {
		t.Errorf("display: %+v", cfg.Display)
	}
	if !cfg.Agent.Enabled || cfg.Serials["serial0"] != "pty" {
		t.Errorf("agent/serial: %+v %+v", cfg.Agent, cfg.Serials)
	}
	if cfg.VMID != 0 || len(cfg.Boot.Order) != 0 {
		t.Errorf("vmid/boot: %d %v", cfg.VMID, cfg.Boot.Order)
	}
}

// TestMergeMinimalDiffs: changing one key alters only the related elements.
func TestMergeMinimalDiffs(t *testing.T) {
	doc := loadFixture(t, "ubuntu2204.inactive.xml")
	base, _ := ParseXML(doc)
	orig, _, _ := parseDomain(base)

	changed := func(t *testing.T, mutate func(c *api.VMConfig)) []string {
		t.Helper()
		cfg, _, _ := parseDomain(base)
		mutate(cfg)
		out, err := Merge(base, cfg, testEnv())
		if err != nil {
			t.Fatal(err)
		}
		return diffTopLevel(base, out)
	}

	if got := changed(t, func(c *api.VMConfig) { c.Memory.SizeMiB = 4096 }); !sameStrings(got, []string{"currentMemory", "memory"}) {
		t.Errorf("memory.size changed %v", got)
	}
	if got := changed(t, func(c *api.VMConfig) { c.CPU.Cores = 2 }); !sameStrings(got, []string{"vcpu"}) {
		t.Errorf("cpu.cores changed %v", got)
	}
	if got := changed(t, func(c *api.VMConfig) {
		c.Nets["net1"] = api.NICConfig{Model: "virtio", MAC: "52:54:00:aa:bb:cc", Network: "default"}
	}); !sameStrings(got, []string{"devices/interface"}) {
		t.Errorf("net1 add changed %v", got)
	}
	if got := changed(t, func(c *api.VMConfig) {
		d := c.Disks["virtio0"]
		d.Cache = "writeback"
		c.Disks["virtio0"] = d
	}); !sameStrings(got, []string{"devices/disk"}) {
		t.Errorf("disk cache changed %v", got)
	}
	if got := changed(t, func(c *api.VMConfig) { c.Description = "hello" }); !sameStrings(got, []string{"description"}) {
		t.Errorf("description changed %v", got)
	}
	if got := changed(t, func(c *api.VMConfig) { c.VMID = 100; c.Node = "omarchyhq"; c.Libvirt.Adopted = true }); !sameStrings(got, []string{"metadata"}) {
		t.Errorf("metadata changed %v", got)
	}
	// An archmox-created VM names its NICs tap<vmid>i<N> (firewall); an
	// adopted one keeps libvirt's vnetX (no target element).
	cfg, _, _ := parseDomain(base)
	cfg.VMID = 9001
	cfg.Nets["net1"] = api.NICConfig{Model: "virtio", MAC: "52:54:00:aa:bb:cc", Network: "default"}
	out, err := Merge(base, cfg, testEnv())
	if err != nil {
		t.Fatal(err)
	}
	for mac, want := range map[string]string{"52:54:00:27:d7:c8": "tap9001i0", "52:54:00:aa:bb:cc": "tap9001i1"} {
		if got := findNIC(out.Child("devices"), mac).Child("target").Attr("dev"); got != want {
			t.Errorf("%s target %q, want %q", mac, got, want)
		}
	}
	cfg.Libvirt.Adopted = true
	if out, err = Merge(base, cfg, testEnv()); err != nil {
		t.Fatal(err)
	}
	if tg := findNIC(out.Child("devices"), "52:54:00:aa:bb:cc").Child("target"); tg != nil {
		t.Errorf("adopted VM got a NIC target: %s", tg.String())
	}
	// a no-op save must not change anything
	if got := changed(t, func(c *api.VMConfig) { *c = *orig }); len(got) != 0 {
		t.Errorf("no-op changed %v", got)
	}

	// the disk element keeps its address after a cache change
	cfg, _, _ = parseDomain(base)
	d := cfg.Disks["virtio0"]
	d.Cache = "writeback"
	cfg.Disks["virtio0"] = d
	out, _ = Merge(base, cfg, testEnv())
	disk := findDisk(out.Child("devices"), "vda")
	if disk.Child("address") == nil || disk.Child("driver").Attr("cache") != "writeback" || disk.Child("driver").Attr("discard") != "unmap" {
		t.Errorf("disk update lost attributes:\n%s", disk)
	}
}

// diffTopLevel lists "elem" or "devices/elem" names whose canonical form
// differs between the two trees.
func diffTopLevel(a, b *Node) []string {
	var out []string
	cmp := func(prefix string, x, y *Node) {
		names := map[string]bool{}
		for _, k := range x.Kids {
			names[k.Name] = true
		}
		for _, k := range y.Kids {
			names[k.Name] = true
		}
		for n := range names {
			var xa, ya []string
			for _, k := range x.Children(n) {
				xa = append(xa, k.Canonical())
			}
			for _, k := range y.Children(n) {
				ya = append(ya, k.Canonical())
			}
			if !sameStrings(xa, ya) {
				out = append(out, prefix+n)
			}
		}
	}
	cmp("", a, b)
	for i, n := range out {
		if n == "devices" {
			out = append(out[:i], out[i+1:]...)
			cmp("devices/", a.Child("devices"), b.Child("devices"))
			break
		}
	}
	sortStrings(out)
	return out
}

// TestRenderFresh: a new guest renders to XML that parses back to the same config.
func TestRenderFresh(t *testing.T) {
	cfg := &api.VMConfig{
		VMID: 9001, Name: "amx-test-9001", Node: "testnode",
		OSType: "l26", Machine: "pc-q35-11.1", BIOS: "ovmf", SecureBoot: true,
		CPU:    api.CPUConfig{Sockets: 1, Cores: 2, Type: "host"},
		Memory: api.MemoryConfig{SizeMiB: 1024},
		Disks: map[string]api.DiskConfig{
			"virtio0": {Volume: "teststore:9001/vm-9001-disk-0.qcow2", Format: "qcow2", Discard: true, Cache: "none"},
			"sata0":   {Volume: "teststore:9001/vm-9001-cloudinit.iso", Media: "cdrom"},
			"scsi1":   {Volume: "none", Media: "cdrom"},
		},
		Nets:    map[string]api.NICConfig{"net0": {Model: "virtio", MAC: "52:54:00:11:22:33", Network: "amxtest0", VLAN: 10, RateMBps: 10}},
		Display: api.DisplayConfig{Type: "std", VNCListen: "socket"},
		Serials: map[string]string{"serial0": "pty"},
		Agent:   api.AgentConfig{Enabled: true},
		Boot:    api.BootConfig{Order: []string{"virtio0", "net0"}, OnBoot: true},
		TPM:     &api.TPMConfig{Version: "2.0"},
		Libvirt: api.LibvirtBinding{DomainName: "vm-9001", UUID: "11111111-2222-3333-4444-555555555555"},
	}
	out, err := Render(cfg, testEnv())
	if err != nil {
		t.Fatal(err)
	}
	back, notes, err := parseDomain(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "rng") {
		t.Errorf("unexpected notes %v", notes)
	}
	back.Node = cfg.Node
	back.Boot.OnBoot = cfg.Boot.OnBoot
	// parsed volumes are path-based
	want := *cfg
	want.Disks = map[string]api.DiskConfig{
		"virtio0": {Volume: "path:/var/lib/archmox-test/9001/vm-9001-disk-0.qcow2", Format: "qcow2", Discard: true, Cache: "none", BootIdx: 1},
		"sata0":   {Volume: "path:/var/lib/archmox-test/9001/vm-9001-cloudinit.iso", Media: "cdrom", Format: "raw"},
		"scsi1":   {Volume: "none", Media: "cdrom", Format: "raw"},
	}
	for slot, d := range want.Disks {
		if got := back.Disks[slot]; got != d {
			t.Errorf("disk %s: got %+v want %+v", slot, got, d)
		}
	}
	if got := back.Nets["net0"]; got.MAC != "52:54:00:11:22:33" || got.Network != "amxtest0" || got.VLAN != 10 || got.RateMBps != 10 {
		t.Errorf("net0: %+v", got)
	}
	if back.BIOS != "ovmf" || !back.SecureBoot || back.Machine != "pc-q35-11.1" || back.TPM == nil || back.TPM.Version != "2.0" {
		t.Errorf("firmware: bios=%s sb=%v machine=%s tpm=%+v", back.BIOS, back.SecureBoot, back.Machine, back.TPM)
	}
	if !sameStrings(back.Boot.Order, cfg.Boot.Order) {
		t.Errorf("boot order %v", back.Boot.Order)
	}
	if back.Memory != cfg.Memory || back.CPU != cfg.CPU || back.Display != cfg.Display || !back.Agent.Enabled || back.Serials["serial0"] != "pty" {
		t.Errorf("mismatch: mem=%+v cpu=%+v display=%+v agent=%+v serials=%+v", back.Memory, back.CPU, back.Display, back.Agent, back.Serials)
	}
	if back.VMID != 9001 || back.Name != "amx-test-9001" || back.Libvirt.DomainName != "vm-9001" {
		t.Errorf("identity: %d %s %s", back.VMID, back.Name, back.Libvirt.DomainName)
	}
	if out.Child("devices").Child("controller") == nil || findController(out.Child("devices"), "scsi") == nil {
		t.Error("scsi controller missing")
	}
	// idempotent: merging the rendered XML with the same config is a no-op
	again, err := Merge(out, cfg, testEnv())
	if err != nil {
		t.Fatal(err)
	}
	if again.Canonical() != out.Canonical() {
		t.Errorf("second merge changed XML:\n%s\n%s", out, again)
	}
}

func TestSlots(t *testing.T) {
	cases := map[string][2]string{"virtio0": {"vda", "virtio"}, "virtio15": {"vdp", "virtio"}, "scsi30": {"sdae", "scsi"}, "sata5": {"sdf", "sata"}, "ide2": {"hdc", "ide"}}
	for slot, want := range cases {
		dev, bus, err := SlotTarget(slot)
		if err != nil || dev != want[0] || bus != want[1] {
			t.Errorf("%s: %s %s %v", slot, dev, bus, err)
		}
		if back, ok := TargetSlot(dev, bus); !ok || back != slot {
			t.Errorf("inverse %s/%s: %s %v", dev, bus, back, ok)
		}
	}
	if _, _, err := SlotTarget("virtio16"); err == nil {
		t.Error("virtio16 accepted")
	}
	if _, ok := TargetSlot("sda", "usb"); ok {
		t.Error("usb bus mapped")
	}
	if s := nextFreeSlot(map[string]api.DiskConfig{"virtio0": {}, "virtio1": {}}, "virtio"); s != "virtio2" {
		t.Errorf("next free %s", s)
	}
}

func TestXMLEscapes(t *testing.T) {
	n := El("domain").Add(El("description").T("a < b & c > d 'q' \"dq\""), El("x", "attr", "it's <&>"))
	s := n.String()
	back, err := ParseXML(s)
	if err != nil {
		t.Fatal(err, s)
	}
	if back.Child("description").Text != "a < b & c > d 'q' \"dq\"" || back.Child("x").Attr("attr") != "it's <&>" {
		t.Errorf("escape round trip failed: %s", s)
	}
}

// libvirt refuses iothread on a SCSI disk ("IOThreads not available for bus
// scsi target sda") and any iothread reference without <iothreads>. The
// wizard default (scsi0 + IO thread) failed live with exactly that.
func TestRenderIOThreads(t *testing.T) {
	cfg := &api.VMConfig{
		VMID: 9002, Name: "amxtest-9002", Node: "testnode", OSType: "l26", Machine: "pc-q35-11.1", BIOS: "seabios",
		CPU: api.CPUConfig{Sockets: 1, Cores: 1, Type: "host"}, Memory: api.MemoryConfig{SizeMiB: 512},
		Disks: map[string]api.DiskConfig{
			"scsi0":   {Volume: "teststore:9002/vm-9002-disk-0.qcow2", Format: "qcow2", IOThread: true},
			"virtio1": {Volume: "teststore:9002/vm-9002-disk-1.qcow2", Format: "qcow2", IOThread: true},
		},
		Display: api.DisplayConfig{Type: "std", VNCListen: "socket"},
		Boot:    api.BootConfig{Order: []string{"scsi0"}},
		Libvirt: api.LibvirtBinding{DomainName: "vm-9002", UUID: "11111111-2222-3333-4444-666666666666"},
	}
	out, err := Render(cfg, testEnv())
	if err != nil {
		t.Fatal(err)
	}
	if it := out.Child("iothreads"); it == nil || strings.TrimSpace(it.Text) != "1" {
		t.Fatalf("no <iothreads>1</iothreads>:\n%s", out)
	}
	devs := out.Child("devices")
	for _, d := range devs.Children("disk") {
		bus, it := d.Child("target").Attr("bus"), d.Child("driver").Attr("iothread")
		if bus == "scsi" && it != "" {
			t.Errorf("scsi disk carries iothread=%q (libvirt refuses it)", it)
		}
		if bus == "virtio" && it != "1" {
			t.Errorf("virtio disk lost its iothread")
		}
	}
	if c := findController(devs, "scsi"); c == nil || c.Child("driver").Attr("iothread") != "1" {
		t.Fatalf("virtio-scsi controller has no iothread:\n%s", out)
	}
	back, _, err := parseDomain(out)
	if err != nil {
		t.Fatal(err)
	}
	if !back.Disks["scsi0"].IOThread || !back.Disks["virtio1"].IOThread {
		t.Fatalf("round trip lost IOThread: %+v", back.Disks)
	}
}

// scsi0 and sata0 both map to target sda. On q35 the cloud-init seed goes
// to the first free SATA slot; picking sata0 next to a scsi0 boot disk
// replaced the disk in the domain (found live: the VM booted iPXE).
func TestCloudInitSlotOnSCSI(t *testing.T) {
	cfg := &api.VMConfig{Machine: "pc-q35-11.1", Disks: map[string]api.DiskConfig{"scsi0": {Volume: "x:1"}, "scsi1": {Volume: "x:1"}}}
	slot := cloudInitSlotFor(cfg)
	dev, _, _ := SlotTarget(slot)
	for s := range cfg.Disks {
		if d, _, _ := SlotTarget(s); d == dev {
			t.Fatalf("cloud-init slot %s shares target %s with %s", slot, dev, s)
		}
	}
	if slot != "scsi2" {
		t.Fatalf("slot = %s, want scsi2 (virtio-scsi: cloud kernels have no AHCI)", slot)
	}
	// virtio-only VM: still SCSI, never SATA
	if s := cloudInitSlotFor(&api.VMConfig{Machine: "q35", Disks: map[string]api.DiskConfig{"virtio0": {Volume: "x:1"}}}); s != "scsi0" {
		t.Fatalf("virtio-only q35: slot = %s, want scsi0", s)
	}
}
