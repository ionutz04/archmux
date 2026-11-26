// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/network"
)

// renderEnv resolves the parts of a config that need other modules:
// volume IDs to host paths (storage) and network IDs to libvirt
// attachments (network). Tests use static maps.
type renderEnv struct {
	Node    string
	Cluster string
	// DiskSource resolves a volid (never "path:..." or "none"; those are
	// handled here) to a host path, format and whether it is a block device.
	DiskSource func(volid string) (path, format string, block bool, err error)
	NIC        func(networkID string) (network.Attachment, error)
	// SerialSocket returns the unix socket path for "socket" serials ("" lets libvirt choose).
	SerialSocket func(cfg *api.VMConfig, serial string) string
}

type diskSource struct {
	Path   string
	Format string
	Block  bool
}

func (e *renderEnv) resolveDisk(dc api.DiskConfig) (diskSource, error) {
	switch {
	case dc.Volume == "none", dc.Volume == "":
		return diskSource{Format: "raw"}, nil
	case dc.Volume == "cdrom":
		return diskSource{Path: "/dev/cdrom", Format: "raw", Block: true}, nil
	}
	vid, err := api.ParseVolID(dc.Volume)
	if err != nil {
		return diskSource{}, err
	}
	if vid.Storage == api.PathStorage {
		f := dc.Format
		if f == "" {
			f = guessFormat(vid.Name, dc.Media == "cdrom")
		}
		return diskSource{Path: vid.Name, Format: f, Block: strings.HasPrefix(vid.Name, "/dev/")}, nil
	}
	if e == nil || e.DiskSource == nil {
		return diskSource{}, api.Unavailable("storage manager not available to resolve %s", dc.Volume)
	}
	p, f, block, err := e.DiskSource(dc.Volume)
	if err != nil {
		return diskSource{}, err
	}
	if dc.Format != "" && dc.Media != "cdrom" {
		f = dc.Format
	}
	if f == "" {
		f = guessFormat(p, dc.Media == "cdrom")
	}
	return diskSource{Path: p, Format: f, Block: block}, nil
}

func guessFormat(path string, cdrom bool) string {
	if cdrom {
		return "raw"
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".qcow2":
		return "qcow2"
	case ".vmdk":
		return "vmdk"
	}
	return "raw"
}

func (e *renderEnv) resolveNIC(id string) (network.Attachment, error) {
	if e == nil || e.NIC == nil {
		// No resolver: a libvirt network with that name is the most
		// likely meaning (default, sportradar); otherwise a bridge.
		return network.Attachment{Kind: "network", LibvirtNetwork: id}, nil
	}
	return e.NIC(id)
}

// ---------------------------------------------------------------- skeleton

// sparePCIePorts is the number of pcie-root-port controllers a new q35
// guest gets (hot-plug headroom; virt-manager uses 14, Proxmox 6+).
const sparePCIePorts = 12

// skeleton is the base for freshly created domains: fixed defaults that
// the model does not cover (clock, lifecycle actions, basic controllers).
func skeleton(cfg *api.VMConfig) *Node {
	d := El("domain", "type", "kvm")
	d.Add(El("name").T(cfg.Libvirt.DomainName))
	if cfg.Libvirt.UUID != "" {
		d.Add(El("uuid").T(cfg.Libvirt.UUID))
	}
	d.Add(El("memory", "unit", "KiB").T("0"), El("currentMemory", "unit", "KiB").T("0"))
	d.Add(El("vcpu", "placement", "static").T("0"))
	d.Add(El("os").Add(El("type", "arch", "x86_64", "machine", "q35").T("hvm")))
	d.Add(El("features").Add(El("acpi"), El("apic")))
	d.Add(El("clock", "offset", "utc").Add(
		El("timer", "name", "rtc", "tickpolicy", "catchup"),
		El("timer", "name", "pit", "tickpolicy", "delay"),
		El("timer", "name", "hpet", "present", "no"),
	))
	d.Add(El("on_poweroff").T("destroy"), El("on_reboot").T("restart"), El("on_crash").T("destroy"))
	d.Add(El("pm").Add(El("suspend-to-mem", "enabled", "no"), El("suspend-to-disk", "enabled", "no")))
	devs := El("devices")
	devs.Add(El("emulator").T("/usr/bin/qemu-system-x86_64"))
	devs.Add(El("controller", "type", "usb", "index", "0", "model", "qemu-xhci", "ports", "15"))
	if !machineIsI440(cfg.Machine) {
		// q35: libvirt only adds the PCIe root ports the initial devices
		// need; spare ones are required for hot-plugging disks and NICs.
		devs.Add(El("controller", "type", "pci", "index", "0", "model", "pcie-root"))
		for i := 1; i <= sparePCIePorts; i++ {
			devs.Add(El("controller", "type", "pci", "index", strconv.Itoa(i), "model", "pcie-root-port"))
		}
	}
	devs.Add(El("input", "type", "tablet", "bus", "usb"))
	devs.Add(El("memballoon", "model", "virtio"))
	devs.Add(El("rng", "model", "virtio").Add(El("backend", "model", "random").T("/dev/urandom")))
	d.Add(devs)
	return d
}

// Render builds the XML for cfg from scratch (new guests).
func Render(cfg *api.VMConfig, env *renderEnv) (*Node, error) {
	base := skeleton(cfg)
	if machineIsI440(cfg.Machine) {
		base.Path("os/type").SetAttr("machine", "pc")
	}
	return Merge(base, cfg, env)
}

func machineIsI440(m string) bool {
	return m == "i440fx" || strings.HasPrefix(m, "pc-i440fx")
}

// ---------------------------------------------------------------- merge

// Merge computes XML = merge(base, cfg): base is cloned and only the owned
// elements whose modeled value differs from what base already expresses
// are rewritten. Unknown elements, attributes and children are preserved,
// so merge(base, parse(base)) == base (round-trip invariant).
func Merge(base *Node, cfg *api.VMConfig, env *renderEnv) (*Node, error) {
	have, _, err := parseDomain(base)
	if err != nil {
		return nil, err
	}
	dom := base.Clone()
	devs := dom.Ensure("devices")

	// identity
	if n := dom.Child("name"); n == nil || n.Text == "" {
		if cfg.Libvirt.DomainName == "" {
			return nil, api.BadRequest("domain name missing")
		}
		dom.Remove("name")
		dom.Kids = append([]*Node{El("name").T(cfg.Libvirt.DomainName)}, dom.Kids...)
	}
	if dom.Child("uuid") == nil && cfg.Libvirt.UUID != "" {
		dom.InsertAfterLast(El("uuid").T(cfg.Libvirt.UUID), "name")
	}
	domName := dom.Child("name").Str()
	wantTitle := ""
	if cfg.Name != "" && cfg.Name != domName {
		wantTitle = cfg.Name
	}
	setTextChild(dom, "title", wantTitle, "uuid", "name")
	setTextChild(dom, "description", cfg.Description, "title", "uuid", "name")

	// archmox metadata
	if cfg.VMID != 0 {
		md := dom.Child("metadata")
		want := metadataElement(cfg, env)
		if md == nil {
			md = dom.InsertAfterLast(El("metadata"), "description", "title", "uuid", "name")
		}
		if cur := md.Child(mdGuest); cur == nil {
			md.Kids = append([]*Node{want}, md.Kids...)
		} else if cur.Canonical() != want.Canonical() {
			md.Replace(cur, want)
		}
	}

	// memory
	if have.Memory.SizeMiB != cfg.Memory.SizeMiB {
		m := dom.Ensure("memory")
		m.Attrs = []Attr{{"unit", "KiB"}}
		m.Text = strconv.Itoa(cfg.Memory.SizeMiB * 1024)
	}
	wantCur := cfg.Memory.SizeMiB
	if cfg.Memory.Balloon > 0 && cfg.Memory.Balloon < cfg.Memory.SizeMiB {
		wantCur = cfg.Memory.Balloon
	}
	haveCur := have.Memory.SizeMiB
	if have.Memory.Balloon > 0 {
		haveCur = have.Memory.Balloon
	}
	if haveCur != wantCur || dom.Child("currentMemory") == nil {
		cm := dom.Child("currentMemory")
		if cm == nil {
			cm = dom.InsertAfterLast(El("currentMemory"), "memory")
		}
		cm.Attrs = []Attr{{"unit", "KiB"}}
		cm.Text = strconv.Itoa(wantCur * 1024)
	}
	if have.Memory.Shared != cfg.Memory.Shared || have.Memory.Hugepages != cfg.Memory.Hugepages {
		mb := dom.Child("memoryBacking")
		if mb == nil {
			mb = dom.InsertAfterLast(El("memoryBacking"), "currentMemory", "memory")
		}
		mb.Remove("hugepages")
		if cfg.Memory.Hugepages {
			mb.Kids = append([]*Node{El("hugepages")}, mb.Kids...)
		}
		if have.Memory.Shared != cfg.Memory.Shared {
			mb.Remove("source")
			mb.Remove("access")
			if cfg.Memory.Shared {
				mb.Add(El("source", "type", "memfd"), El("access", "mode", "shared"))
			}
		}
		if len(mb.Kids) == 0 {
			dom.RemoveNode(mb)
		}
	}

	// cpu
	wantVCPU := cfg.CPU.Sockets * cfg.CPU.Cores
	if wantVCPU <= 0 {
		wantVCPU = cfg.CPU.Cores
	}
	if have.CPU.Sockets*have.CPU.Cores != wantVCPU || have.CPU.Sockets != cfg.CPU.Sockets && cfg.CPU.Sockets > 0 {
		v := dom.Child("vcpu")
		if v == nil {
			v = dom.InsertAfterLast(El("vcpu", "placement", "static"), "memoryBacking", "currentMemory", "memory")
		}
		v.Text = strconv.Itoa(wantVCPU)
		cpu := dom.Child("cpu")
		if cfg.CPU.Sockets > 1 || (cpu != nil && cpu.Child("topology") != nil) {
			if cpu == nil {
				cpu = insertCPU(dom)
			}
			s := cfg.CPU.Sockets
			if s < 1 {
				s = 1
			}
			topo := cpu.Ensure("topology")
			topo.Attrs = []Attr{{"sockets", strconv.Itoa(s)}, {"dies", "1"}, {"clusters", "1"}, {"cores", strconv.Itoa(wantVCPU / s)}, {"threads", "1"}}
		}
	}
	if cfg.CPU.Type != "" && have.CPU.Type != cfg.CPU.Type {
		cpu := dom.Child("cpu")
		if cpu == nil {
			cpu = insertCPU(dom)
		}
		cpu.Remove("model")
		cpu.Remove("vendor")
		switch cfg.CPU.Type {
		case "host", "host-passthrough":
			cpu.SetAttr("mode", "host-passthrough")
			if !cpu.HasAttr("check") {
				cpu.SetAttr("check", "none")
			}
			if !cpu.HasAttr("migratable") {
				cpu.SetAttr("migratable", "on")
			}
		case "host-model":
			cpu.SetAttr("mode", "host-model")
			cpu.DelAttr("migratable")
			if !cpu.HasAttr("check") {
				cpu.SetAttr("check", "partial")
			}
		case "max":
			cpu.SetAttr("mode", "maximum")
		default:
			cpu.SetAttr("mode", "custom")
			cpu.SetAttr("match", "exact")
			cpu.DelAttr("migratable")
			if !cpu.HasAttr("check") {
				cpu.SetAttr("check", "partial")
			}
			cpu.Kids = append([]*Node{El("model", "fallback", "forbid").T(cfg.CPU.Type)}, cpu.Kids...)
		}
	}
	if have.CPU.Flags != cfg.CPU.Flags {
		cpu := dom.Child("cpu")
		if cpu == nil {
			cpu = insertCPU(dom)
		}
		cpu.RemoveAll("feature")
		for _, f := range strings.Split(cfg.CPU.Flags, ";") {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			pol := "require"
			if strings.HasPrefix(f, "-") {
				pol = "disable"
			}
			cpu.Add(El("feature", "policy", pol, "name", strings.TrimLeft(f, "+-")))
		}
	}
	if have.CPU.Units != cfg.CPU.Units || have.CPU.Limit != cfg.CPU.Limit {
		ct := dom.Child("cputune")
		if ct == nil {
			ct = dom.InsertAfterLast(El("cputune"), "vcpu", "memoryBacking", "currentMemory", "memory")
		}
		if have.CPU.Units != cfg.CPU.Units {
			ct.Remove("shares")
			if cfg.CPU.Units > 0 {
				ct.Kids = append([]*Node{El("shares").T(strconv.Itoa(cfg.CPU.Units))}, ct.Kids...)
			}
		}
		if have.CPU.Limit != cfg.CPU.Limit {
			ct.Remove("period")
			ct.Remove("quota")
			if cfg.CPU.Limit > 0 {
				ct.Add(El("period").T("100000"), El("quota").T(strconv.Itoa(int(math.Round(cfg.CPU.Limit*100000)))))
			}
		}
		if len(ct.Kids) == 0 {
			dom.RemoveNode(ct)
		}
	}

	// os: machine, firmware
	os := dom.Ensure("os")
	ostype := os.Ensure("type")
	if ostype.Text == "" {
		ostype.Text = "hvm"
	}
	if !ostype.HasAttr("arch") {
		ostype.SetAttr("arch", "x86_64")
	}
	if cfg.Machine != "" && have.Machine != cfg.Machine {
		ostype.SetAttr("machine", cfg.Machine)
	}
	if cfg.BIOS != "" && (have.BIOS != cfg.BIOS || have.SecureBoot != cfg.SecureBoot) {
		os.Remove("loader")
		os.Remove("firmware")
		if cfg.BIOS == "ovmf" {
			os.SetAttr("firmware", "efi")
			sb := "no"
			if cfg.SecureBoot {
				sb = "yes"
			}
			fw := El("firmware").Add(El("feature", "enabled", sb, "name", "secure-boot"))
			if cfg.SecureBoot {
				fw.Add(El("feature", "enabled", "no", "name", "enrolled-keys"))
			}
			os.InsertAfterLast(fw, "type")
		} else {
			os.DelAttr("firmware")
			os.Remove("nvram")
		}
	}
	if cfg.BIOS == "ovmf" {
		wantNV := ""
		if cfg.EFIDisk != nil {
			src, err := env.resolveDisk(*cfg.EFIDisk)
			if err != nil {
				return nil, fmt.Errorf("efidisk: %w", err)
			}
			wantNV = src.Path
		}
		haveNV := ""
		if have.EFIDisk != nil {
			if v, err := api.ParseVolID(have.EFIDisk.Volume); err == nil {
				haveNV = v.Name
			}
		}
		if wantNV != haveNV {
			os.Remove("nvram")
			if wantNV != "" {
				os.InsertAfterLast(El("nvram").T(wantNV), "loader", "firmware", "type")
			}
		}
	}

	// features: hyperv for windows guests
	wantHV := strings.HasPrefix(cfg.OSType, "win")
	feat := dom.Ensure("features")
	if haveHV := feat.Child("hyperv") != nil; haveHV != wantHV {
		feat.Remove("hyperv")
		if wantHV {
			feat.Add(El("hyperv", "mode", "custom").Add(
				El("relaxed", "state", "on"), El("vapic", "state", "on"),
				El("spinlocks", "state", "on", "retries", "8191"),
			))
		}
	}

	// disks (matched by target dev <-> slot)
	for _, slot := range SortedDiskSlots(cfg.Disks) {
		dc := cfg.Disks[slot]
		if strings.HasPrefix(slot, "unused") {
			continue
		}
		dev, bus, err := SlotTarget(slot)
		if err != nil {
			return nil, err
		}
		src, err := env.resolveDisk(dc)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", slot, err)
		}
		existing := findDisk(devs, dev)
		if existing == nil {
			n, err := buildDisk(dev, bus, dc, src)
			if err != nil {
				return nil, err
			}
			devs.InsertAfterLast(n, "disk", "emulator")
			continue
		}
		hd := have.Disks[slot]
		hsrc, _ := (&renderEnv{}).resolveDisk(hd)
		if !diskEqual(hd, hsrc, dc, src) {
			if err := updateDisk(existing, dc, src); err != nil {
				return nil, err
			}
		}
	}
	for _, d := range devs.Children("disk") {
		tgt := d.Child("target")
		slot, ok := TargetSlot(tgt.Attr("dev"), tgt.Attr("bus"))
		if !ok {
			continue
		}
		if _, keep := cfg.Disks[slot]; !keep {
			if _, modeled := have.Disks[slot]; modeled {
				devs.RemoveNode(d)
			}
		}
	}
	if needsSCSI(cfg) && findController(devs, "scsi") == nil {
		devs.InsertAfterLast(El("controller", "type", "scsi", "index", "0", "model", "virtio-scsi"), "controller", "disk", "emulator")
	}
	renderIOThreads(dom, devs, cfg)
	if needsSATA(cfg) && machineIsI440(cfg.Machine) && findController(devs, "sata") == nil {
		devs.InsertAfterLast(El("controller", "type", "sata", "index", "0"), "controller", "disk", "emulator")
	}

	// nics (matched by MAC)
	haveByMAC := map[string]api.NICConfig{}
	for _, n := range have.Nets {
		haveByMAC[strings.ToLower(n.MAC)] = n
	}
	wantMACs := map[string]bool{}
	for _, slot := range SortedNetSlots(cfg.Nets) {
		nc := cfg.Nets[slot]
		mac := strings.ToLower(nc.MAC)
		if mac == "" {
			return nil, api.BadRequest("%s: MAC address missing", slot)
		}
		wantMACs[mac] = true
		att, err := env.resolveNIC(nc.Network)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", slot, err)
		}
		target := NICTarget(cfg, slot)
		existing := findNIC(devs, mac)
		if existing == nil {
			devs.InsertAfterLast(buildNIC(nc, att, target), "interface", "filesystem", "controller", "disk", "emulator")
			continue
		}
		hn, ok := haveByMAC[mac]
		if !ok || !nicEqual(hn, nc, att) {
			updateNIC(existing, nc, att)
		}
		if target != "" && existing.Child("target").Attr("dev") != target {
			setNICTarget(existing, target)
		} else if target == "" && !ok {
			existing.Remove("target")
		}
	}
	for _, n := range devs.Children("interface") {
		mac := strings.ToLower(n.Child("mac").Attr("address"))
		if _, modeled := haveByMAC[mac]; modeled && !wantMACs[mac] {
			devs.RemoveNode(n)
		}
	}

	// boot order
	if !sameStrings(have.Boot.Order, cfg.Boot.Order) {
		os.RemoveAll("boot")
		for _, d := range devs.Kids {
			if d.Name == "disk" || d.Name == "interface" {
				d.Remove("boot")
			}
		}
		if len(cfg.Boot.Order) == 0 {
			os.InsertAfterLast(El("boot", "dev", "hd"), "nvram", "loader", "firmware", "type")
		}
		for i, slot := range cfg.Boot.Order {
			var target *Node
			if dev, _, err := SlotTarget(slot); err == nil {
				target = findDisk(devs, dev)
			} else if nc, ok := cfg.Nets[slot]; ok {
				target = findNIC(devs, strings.ToLower(nc.MAC))
			}
			if target == nil {
				return nil, api.BadRequest("boot order refers to unknown device %q", slot)
			}
			target.InsertAfterLast(El("boot", "order", strconv.Itoa(i+1)), "target", "model", "source")
		}
	}

	// display
	wantDisplay := cfg.Display.Type
	if wantDisplay == "" {
		wantDisplay = "std"
	}
	wantListen := cfg.Display.VNCListen
	if wantListen == "" {
		wantListen = "socket"
	}
	switch wantDisplay {
	case "none", "serial0":
		removeVNC(devs)
		devs.RemoveAll("video")
	default:
		g := findVNC(devs)
		if g == nil || parseVNCListen(g) != wantListen {
			removeVNC(devs)
			devs.InsertAfterLast(buildGraphics(wantListen), "graphics", "input", "channel", "console", "serial", "interface", "disk")
		}
		v := devs.Child("video")
		if v == nil {
			devs.InsertAfterLast(El("video").Add(El("model", "type", displayToVideo(wantDisplay))), "audio", "graphics")
		} else if videoToDisplay(v.Child("model").Attr("type")) != wantDisplay {
			m := v.Ensure("model")
			m.SetAttr("type", displayToVideo(wantDisplay))
			if displayToVideo(wantDisplay) != "qxl" {
				m.DelAttr("ram")
				m.DelAttr("vgamem")
			}
		}
	}

	// serials
	wantSerials := cfg.Serials
	if wantSerials == nil && wantDisplay == "serial0" {
		wantSerials = map[string]string{"serial0": "pty"}
	}
	if !reflect.DeepEqual(normSerials(have.Serials), normSerials(wantSerials)) {
		for _, s := range devs.Children("serial") {
			tt := s.Child("target").Attr("type")
			if tt == "" || tt == "isa-serial" {
				devs.RemoveNode(s)
			}
		}
		for _, c := range devs.Children("console") {
			if t := c.Child("target"); t == nil || t.Attr("type") == "serial" || t.Attr("type") == "" {
				devs.RemoveNode(c)
			}
		}
		ports := make([]string, 0, len(wantSerials))
		for p := range wantSerials {
			ports = append(ports, p)
		}
		sort.Strings(ports)
		for _, p := range ports {
			m := serialRe.FindStringSubmatch(p)
			if m == nil {
				return nil, api.BadRequest("invalid serial %q", p)
			}
			path := ""
			if wantSerials[p] == "socket" && env != nil && env.SerialSocket != nil {
				path = env.SerialSocket(cfg, p)
			}
			s, c := buildSerial(m[1], wantSerials[p], path)
			devs.InsertAfterLast(s, "serial", "interface", "filesystem", "controller", "disk")
			if c != nil {
				devs.InsertAfterLast(c, "console", "serial")
			}
		}
	}

	// guest agent channel
	if have.Agent.Enabled != cfg.Agent.Enabled {
		for _, c := range devs.Children("channel") {
			if c.Child("target").Attr("name") == "org.qemu.guest_agent.0" {
				devs.RemoveNode(c)
			}
		}
		if cfg.Agent.Enabled {
			devs.InsertAfterLast(El("channel", "type", "unix").Add(El("target", "type", "virtio", "name", "org.qemu.guest_agent.0")),
				"channel", "console", "serial", "interface", "disk")
		}
	}

	// tpm
	if (have.TPM == nil) != (cfg.TPM == nil) || (cfg.TPM != nil && have.TPM.Version != cfg.TPM.Version) {
		devs.RemoveAll("tpm")
		if cfg.TPM != nil {
			v := cfg.TPM.Version
			if v == "" {
				v = "2.0"
			}
			devs.InsertAfterLast(El("tpm", "model", "tpm-crb").Add(El("backend", "type", "emulator", "version", v)), "tpm", "video", "graphics", "channel", "serial", "interface", "disk")
		}
	}

	return dom, nil
}

func insertCPU(dom *Node) *Node {
	return dom.InsertAfterLast(El("cpu"), "features", "os", "cputune", "vcpu")
}

func setTextChild(dom *Node, name, want string, after ...string) {
	cur := dom.Child(name)
	switch {
	case want == "" && cur != nil:
		dom.RemoveNode(cur)
	case want != "" && cur == nil:
		dom.InsertAfterLast(El(name).T(want), after...)
	case want != "" && cur.Text != want:
		cur.Text = want
	}
}

func normSerials(m map[string]string) map[string]string {
	if len(m) == 0 {
		return map[string]string{}
	}
	return m
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// renderIOThreads gives the domain one IOThread when a disk asks for it:
// virtio disks reference it directly, SCSI disks share it through the
// virtio-scsi controller's <driver iothread='1'/>. Without <iothreads>
// libvirt refuses the reference ("IOThreads not available for bus scsi").
func renderIOThreads(dom, devs *Node, cfg *api.VMConfig) {
	any, scsi := false, false
	for slot, d := range cfg.Disks {
		if d.IOThread && d.Media != "cdrom" {
			any = true
			if strings.HasPrefix(slot, "scsi") {
				scsi = true
			}
		}
	}
	if c := findController(devs, "scsi"); c != nil && c.Attr("model") == "virtio-scsi" {
		if scsi {
			c.Ensure("driver").SetAttr("iothread", "1")
		} else if drv := c.Child("driver"); drv != nil {
			drv.DelAttr("iothread")
			if len(drv.Attrs) == 0 && len(drv.Kids) == 0 {
				c.RemoveNode(drv)
			}
		}
	}
	if any {
		if it := dom.Child("iothreads"); it == nil {
			dom.InsertAfterLast(El("iothreads").T("1"), "vcpu", "memoryBacking", "currentMemory", "memory")
		} else if n, _ := strconv.Atoi(strings.TrimSpace(it.Text)); n < 1 {
			it.Text = "1"
		}
	}
}

func needsSCSI(cfg *api.VMConfig) bool {
	for s := range cfg.Disks {
		if strings.HasPrefix(s, "scsi") {
			return true
		}
	}
	return false
}

func needsSATA(cfg *api.VMConfig) bool {
	for s := range cfg.Disks {
		if strings.HasPrefix(s, "sata") {
			return true
		}
	}
	return false
}

func findController(devs *Node, typ string) *Node {
	for _, c := range devs.Children("controller") {
		if c.Attr("type") == typ {
			return c
		}
	}
	return nil
}

func findDisk(devs *Node, dev string) *Node {
	for _, d := range devs.Children("disk") {
		if d.Child("target").Attr("dev") == dev {
			return d
		}
	}
	return nil
}

func findNIC(devs *Node, mac string) *Node {
	for _, n := range devs.Children("interface") {
		if strings.EqualFold(n.Child("mac").Attr("address"), mac) {
			return n
		}
	}
	return nil
}

func findVNC(devs *Node) *Node {
	for _, g := range devs.Children("graphics") {
		if g.Attr("type") == "vnc" {
			return g
		}
	}
	return nil
}

func removeVNC(devs *Node) {
	for _, g := range devs.Children("graphics") {
		if g.Attr("type") == "vnc" {
			devs.RemoveNode(g)
		}
	}
}

// ---------------------------------------------------------------- element builders

func metadataElement(cfg *api.VMConfig, env *renderEnv) *Node {
	g := El(mdGuest, mdXMLNS, hypervisor.MetadataNS)
	g.Add(El(mdPrefix + ":vmid").T(strconv.Itoa(int(cfg.VMID))))
	node := cfg.Node
	if node == "" && env != nil {
		node = env.Node
	}
	if node != "" {
		g.Add(El(mdPrefix + ":node").T(node))
	}
	if env != nil && env.Cluster != "" {
		g.Add(El(mdPrefix + ":cluster").T(env.Cluster))
	}
	g.Add(El(mdPrefix + ":onboot").T(strconv.FormatBool(cfg.Boot.OnBoot)))
	if cfg.Boot.Startup != (api.StartupOrder{}) {
		g.Add(El(mdPrefix+":startup", "order", strconv.Itoa(cfg.Boot.Startup.Order), "up", strconv.Itoa(cfg.Boot.Startup.Up), "down", strconv.Itoa(cfg.Boot.Startup.Down)))
	}
	if len(cfg.Tags) > 0 {
		g.Add(El(mdPrefix + ":tags").T(strings.Join(cfg.Tags, ";")))
	}
	if cfg.OSType != "" {
		g.Add(El(mdPrefix + ":ostype").T(cfg.OSType))
	}
	if cfg.Protection {
		g.Add(El(mdPrefix + ":protection").T("true"))
	}
	if cfg.Template {
		g.Add(El(mdPrefix + ":template").T("true"))
	}
	if cfg.Libvirt.Adopted {
		g.Add(El(mdPrefix + ":adopted").T("true"))
	}
	return g
}

func diskEqual(a api.DiskConfig, as diskSource, b api.DiskConfig, bs diskSource) bool {
	norm := func(d api.DiskConfig, s diskSource) api.DiskConfig {
		d.Volume = s.Path
		d.Format = s.Format
		d.SizeB = 0
		d.Backup = nil
		d.BootIdx = 0
		if d.Media == "" {
			d.Media = "disk"
		}
		if d.Media == "cdrom" {
			d.ReadOnly = false
			d.Format = "raw"
		}
		if d.Limits != nil && *d.Limits == (api.IOLimits{}) {
			d.Limits = nil
		}
		return d
	}
	return reflect.DeepEqual(norm(a, as), norm(b, bs))
}

func buildDisk(dev, bus string, dc api.DiskConfig, src diskSource) (*Node, error) {
	device := "disk"
	if dc.Media == "cdrom" {
		device = "cdrom"
	}
	typ := "file"
	if src.Block {
		typ = "block"
	}
	d := El("disk", "type", typ, "device", device)
	d.Add(El("driver", "name", "qemu", "type", src.Format))
	if src.Path != "" {
		if src.Block {
			d.Add(El("source", "dev", src.Path))
		} else {
			d.Add(El("source", "file", src.Path))
		}
	}
	d.Add(El("target", "dev", dev, "bus", bus))
	if err := updateDisk(d, dc, src); err != nil {
		return nil, err
	}
	return d, nil
}

// updateDisk rewrites the modeled parts of an existing disk element and
// keeps everything else (address, alias, backingStore, ...).
func updateDisk(d *Node, dc api.DiskConfig, src diskSource) error {
	if dc.Media == "cdrom" {
		d.SetAttr("device", "cdrom")
	} else {
		d.SetAttr("device", "disk")
	}
	drv := d.Child("driver")
	if drv == nil {
		drv = &Node{Name: "driver"}
		d.Kids = append([]*Node{drv}, d.Kids...)
	}
	if !drv.HasAttr("name") {
		drv.SetAttr("name", "qemu")
	}
	drv.SetAttr("type", src.Format)
	setOrDel := func(n *Node, k, v string) {
		if v == "" {
			n.DelAttr(k)
		} else {
			n.SetAttr(k, v)
		}
	}
	setOrDel(drv, "cache", dc.Cache)
	disc := ""
	if dc.Discard {
		disc = "unmap"
	}
	setOrDel(drv, "discard", disc)
	setOrDel(drv, "io", dc.AIO)
	// libvirt takes a per-disk iothread only on virtio-blk; a SCSI disk gets
	// it through its virtio-scsi controller (see renderIOThreads).
	if dc.IOThread && d.Child("target").Attr("bus") == "virtio" {
		drv.SetAttr("iothread", "1")
	} else {
		drv.DelAttr("iothread")
	}
	// source
	d.Remove("source")
	if src.Path != "" {
		typ := "file"
		s := El("source", "file", src.Path)
		if src.Block {
			typ = "block"
			s = El("source", "dev", src.Path)
		}
		d.SetAttr("type", typ)
		d.InsertAfterLast(s, "driver")
	} else {
		d.SetAttr("type", "file")
	}
	tgt := d.Child("target")
	if dc.SSD {
		tgt.SetAttr("rotation_rate", "1")
	} else {
		tgt.DelAttr("rotation_rate")
	}
	d.Remove("readonly")
	if dc.ReadOnly || dc.Media == "cdrom" {
		d.InsertAfterLast(El("readonly"), "target")
	}
	d.Remove("serial")
	if dc.Serial != "" {
		d.InsertAfterLast(El("serial").T(dc.Serial), "readonly", "target")
	}
	d.Remove("iotune")
	if dc.Limits != nil && *dc.Limits != (api.IOLimits{}) {
		it := El("iotune")
		add := func(name string, v int64) {
			if v > 0 {
				it.Add(El(name).T(strconv.FormatInt(v, 10)))
			}
		}
		add("read_bytes_sec", dc.Limits.ReadBps)
		add("write_bytes_sec", dc.Limits.WriteBps)
		add("read_iops_sec", dc.Limits.ReadIOPS)
		add("write_iops_sec", dc.Limits.WriteIOPS)
		d.InsertAfterLast(it, "serial", "readonly", "target")
	}
	return nil
}

func nicEqual(a, b api.NICConfig, att network.Attachment) bool {
	// a is parsed (Network = libvirt network name or bridge).
	target := att.LibvirtNetwork
	if att.Kind == "bridge" {
		target = att.Bridge
	}
	if a.Network != target {
		return false
	}
	norm := func(n api.NICConfig) api.NICConfig {
		n.Network = ""
		n.MAC = strings.ToLower(n.MAC)
		n.Firewall = false
		if n.Model == "" {
			n.Model = "virtio"
		}
		if len(n.Trunks) == 0 {
			n.Trunks = nil
		}
		return n
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

func buildNIC(nc api.NICConfig, att network.Attachment, target string) *Node {
	n := El("interface", "type", "network")
	n.Add(El("mac", "address", strings.ToLower(nc.MAC)))
	n.Add(El("source", "network", att.LibvirtNetwork))
	n.Add(El("model", "type", "virtio"))
	updateNIC(n, nc, att)
	setNICTarget(n, target)
	return n
}

// NICTarget is the host interface name of NIC slot netN of an
// archmox-created VM: "tap<vmid>i<N>" (the firewall keys guest rules by
// it, WORKPLAN §5). Adopted VMs return "": they keep libvirt's
// auto-generated vnetX names and get no guest-level firewall.
func NICTarget(cfg *api.VMConfig, slot string) string {
	if cfg == nil || cfg.Libvirt.Adopted || cfg.VMID == 0 {
		return ""
	}
	i, err := NetSlotIndex(slot)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("tap%di%d", cfg.VMID, i)
}

// setNICTarget sets <target dev=.../> ("" removes it so libvirt picks a
// vnetX name).
func setNICTarget(n *Node, dev string) {
	if dev == "" {
		n.Remove("target")
		return
	}
	t := n.Child("target")
	if t == nil {
		t = n.InsertAfterLast(El("target"), "source", "mac")
	}
	t.Attrs = []Attr{{"dev", dev}}
}

func updateNIC(n *Node, nc api.NICConfig, att network.Attachment) {
	n.Ensure("mac").SetAttr("address", strings.ToLower(nc.MAC))
	src := n.Child("source")
	if src == nil {
		src = n.InsertAfterLast(El("source"), "mac")
	}
	if att.Kind == "bridge" {
		n.SetAttr("type", "bridge")
		src.Attrs = []Attr{{"bridge", att.Bridge}}
	} else {
		n.SetAttr("type", "network")
		src.Attrs = []Attr{{"network", att.LibvirtNetwork}}
	}
	model := nc.Model
	if model == "" {
		model = "virtio"
	}
	m := n.Child("model")
	if m == nil {
		m = n.InsertAfterLast(El("model"), "vlan", "source", "mac")
	}
	m.SetAttr("type", model)
	n.Remove("vlan")
	if nc.VLAN > 0 || len(nc.Trunks) > 0 {
		v := El("vlan")
		if len(nc.Trunks) > 0 {
			v.SetAttr("trunk", "yes")
			if nc.VLAN > 0 {
				v.Add(El("tag", "id", strconv.Itoa(nc.VLAN), "nativeMode", "untagged"))
			}
			for _, t := range nc.Trunks {
				v.Add(El("tag", "id", strconv.Itoa(t)))
			}
		} else {
			v.Add(El("tag", "id", strconv.Itoa(nc.VLAN)))
		}
		n.InsertAfterLast(v, "source", "mac")
	}
	n.Remove("mtu")
	if nc.MTU > 0 {
		n.InsertAfterLast(El("mtu", "size", strconv.Itoa(nc.MTU)), "model", "vlan", "source")
	}
	n.Remove("driver")
	if nc.Queues > 0 {
		n.InsertAfterLast(El("driver", "name", "vhost", "queues", strconv.Itoa(nc.Queues)), "model")
	}
	n.Remove("bandwidth")
	if nc.RateMBps > 0 {
		kb := strconv.Itoa(int(math.Round(nc.RateMBps * 1024)))
		n.InsertAfterLast(El("bandwidth").Add(El("inbound", "average", kb), El("outbound", "average", kb)), "mtu", "driver", "model")
	}
	n.Remove("link")
	if nc.LinkDown {
		n.InsertAfterLast(El("link", "state", "down"), "bandwidth", "mtu", "driver", "model")
	}
}

func buildGraphics(listen string) *Node {
	g := El("graphics", "type", "vnc")
	switch {
	case listen == "socket":
		g.SetAttr("socket", "")
		g.DelAttr("socket")
		g.Add(El("listen", "type", "socket"))
	case strings.HasPrefix(listen, "socket:"):
		g.Add(El("listen", "type", "socket", "socket", strings.TrimPrefix(listen, "socket:")))
	case listen == "none":
		g.Add(El("listen", "type", "none"))
	default:
		addr, port := listen, ""
		if i := strings.LastIndexByte(listen, ':'); i > 0 && !strings.Contains(listen[i+1:], ":") {
			addr, port = listen[:i], listen[i+1:]
		}
		if port != "" {
			g.SetAttr("port", port)
			g.SetAttr("autoport", "no")
		} else {
			g.SetAttr("port", "-1")
			g.SetAttr("autoport", "yes")
		}
		g.SetAttr("listen", addr)
		g.Add(El("listen", "type", "address", "address", addr))
	}
	return g
}

func buildSerial(port, mode, path string) (serial, console *Node) {
	s := El("serial", "type", "pty")
	if mode == "socket" {
		s.SetAttr("type", "unix")
		src := El("source", "mode", "bind")
		if path != "" {
			src.SetAttr("path", path)
		}
		s.Add(src)
	}
	s.Add(El("target", "type", "isa-serial", "port", port).Add(El("model", "name", "isa-serial")))
	if port == "0" {
		c := El("console", "type", s.Attr("type"))
		if mode == "socket" {
			src := El("source", "mode", "bind")
			if path != "" {
				src.SetAttr("path", path)
			}
			c.Add(src)
		}
		c.Add(El("target", "type", "serial", "port", "0"))
		return s, c
	}
	return s, nil
}

// deviceXML renders one device element for attach/detach/update.
func deviceXML(n *Node) string { return n.String() }
