// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package vm

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/hypervisor"
)

// Archmox metadata element names (namespace hypervisor.MetadataNS).
const (
	mdPrefix = "archmox"
	mdGuest  = "archmox:guest"
	mdXMLNS  = "xmlns:archmox"
)

// parseDomain converts a domain XML tree into a VMConfig (best effort).
// notes lists elements the model does not cover; they survive through
// the base XML (docs/ARCHITECTURE.md §5.2). Volumes outside the model's
// knowledge are "path:/abs"; the module maps them to volids with
// storage.FindByPath afterwards.
func parseDomain(dom *Node) (*api.VMConfig, []string, error) {
	if dom.Name != "domain" {
		return nil, nil, api.BadRequest("not a libvirt domain document (root <%s>)", dom.Name)
	}
	cfg := &api.VMConfig{
		Disks:   map[string]api.DiskConfig{},
		Nets:    map[string]api.NICConfig{},
		Serials: map[string]string{},
	}
	var notes []string
	note := func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) }

	cfg.Libvirt.DomainName = dom.Child("name").Str()
	cfg.Libvirt.UUID = dom.Child("uuid").Str()
	cfg.Name = cfg.Libvirt.DomainName
	if t := dom.Child("title"); t != nil && t.Text != "" {
		cfg.Name = t.Text
	}
	cfg.Description = dom.Child("description").Str()

	// archmox metadata
	if md := dom.Child("metadata"); md != nil {
		for _, k := range md.Kids {
			if k.Name == mdGuest {
				parseMetadata(k, cfg)
			} else if !strings.HasPrefix(k.Name, "libosinfo:") {
				note("metadata element <%s> preserved", k.Name)
			}
		}
	}

	// memory
	maxKiB := memKiB(dom.Child("memory"))
	curKiB := memKiB(dom.Child("currentMemory"))
	cfg.Memory.SizeMiB = int(math.Round(float64(maxKiB) / 1024))
	if curKiB > 0 && curKiB < maxKiB {
		cfg.Memory.Balloon = int(math.Round(float64(curKiB) / 1024))
	}
	if mb := dom.Child("memoryBacking"); mb != nil {
		if mb.Child("source").Attr("type") == "memfd" && mb.Child("access").Attr("mode") == "shared" {
			cfg.Memory.Shared = true
		} else if mb.Child("access").Attr("mode") == "shared" {
			cfg.Memory.Shared = true
			note("memoryBacking: shared access without memfd source preserved")
		}
		if mb.Child("hugepages") != nil {
			cfg.Memory.Hugepages = true
		}
	}

	// cpu
	vcpus, _ := strconv.Atoi(strings.TrimSpace(dom.Child("vcpu").Str()))
	cfg.CPU.Sockets, cfg.CPU.Cores = 1, vcpus
	if cpu := dom.Child("cpu"); cpu != nil {
		if topo := cpu.Child("topology"); topo != nil {
			s, _ := strconv.Atoi(topo.Attr("sockets"))
			c, _ := strconv.Atoi(topo.Attr("cores"))
			t, _ := strconv.Atoi(topo.Attr("threads"))
			if s > 0 && c > 0 {
				cfg.CPU.Sockets, cfg.CPU.Cores = s, c
				if t > 1 {
					cfg.CPU.Cores = c * t
					note("cpu topology with threads=%d flattened into cores", t)
				}
			}
		}
		switch cpu.Attr("mode") {
		case "host-passthrough", "":
			if cpu.Attr("mode") == "" && cpu.Child("model") == nil {
				cfg.CPU.Type = ""
			} else {
				cfg.CPU.Type = "host"
			}
		case "host-model":
			cfg.CPU.Type = "host-model"
		case "maximum":
			cfg.CPU.Type = "max"
		case "custom":
			cfg.CPU.Type = cpu.Child("model").Str()
		}
		if cpu.Attr("mode") == "" && cpu.Child("model") != nil {
			cfg.CPU.Type = cpu.Child("model").Str()
		}
		var flags []string
		for _, f := range cpu.Children("feature") {
			switch f.Attr("policy") {
			case "require", "force":
				flags = append(flags, "+"+f.Attr("name"))
			case "disable", "forbid":
				flags = append(flags, "-"+f.Attr("name"))
			default:
				flags = append(flags, "+"+f.Attr("name"))
			}
		}
		cfg.CPU.Flags = strings.Join(flags, ";")
	}
	if ct := dom.Child("cputune"); ct != nil {
		if s := ct.Child("shares"); s != nil {
			cfg.CPU.Units, _ = strconv.Atoi(strings.TrimSpace(s.Text))
		}
		q, _ := strconv.ParseFloat(strings.TrimSpace(ct.Child("quota").Str()), 64)
		p, _ := strconv.ParseFloat(strings.TrimSpace(ct.Child("period").Str()), 64)
		if q > 0 && p > 0 {
			cfg.CPU.Limit = math.Round(q/p*100) / 100
		}
	}

	// os / firmware
	if os := dom.Child("os"); os != nil {
		cfg.Machine = os.Child("type").Attr("machine")
		loader := os.Child("loader")
		if os.Attr("firmware") == "efi" || (loader != nil && loader.Attr("type") == "pflash") {
			cfg.BIOS = "ovmf"
		} else {
			cfg.BIOS = "seabios"
		}
		if loader != nil && loader.Attr("secure") == "yes" {
			cfg.SecureBoot = true
		}
		if fw := os.Child("firmware"); fw != nil {
			for _, f := range fw.Children("feature") {
				if f.Attr("name") == "secure-boot" {
					cfg.SecureBoot = f.Attr("enabled") == "yes"
				}
			}
		}
		if nv := os.Child("nvram"); nv != nil && strings.TrimSpace(nv.Text) != "" {
			cfg.EFIDisk = &api.DiskConfig{Volume: api.PathStorage + ":" + strings.TrimSpace(nv.Text), Format: "raw"}
		}
	}

	// features: hyperv enlightenments mean a Windows guest
	cfg.OSType = "l26"
	if f := dom.Child("features"); f != nil && f.Child("hyperv") != nil {
		cfg.OSType = "win10"
	}
	if md := dom.Child("metadata"); md != nil {
		if g := md.Child(mdGuest); g != nil && g.Child(mdPrefix+":ostype") != nil {
			cfg.OSType = strings.TrimSpace(g.Child(mdPrefix + ":ostype").Str())
		}
	}

	// devices
	devs := dom.Child("devices")
	type bootDev struct {
		order int
		slot  string
	}
	var boots []bootDev
	netIdx := 0
	if devs != nil {
		for _, d := range devs.Kids {
			switch d.Name {
			case "disk":
				slot, dc, ok, why := parseDisk(d)
				if !ok {
					note("disk %s (%s) preserved: %s", d.Child("target").Attr("dev"), d.Attr("device"), why)
					continue
				}
				if _, dup := cfg.Disks[slot]; dup {
					note("disk %s maps to slot %s already in use; preserved", d.Child("target").Attr("dev"), slot)
					continue
				}
				if strings.HasPrefix(slot, "scsi") && dc.Media != "cdrom" && scsiIOThread(devs) {
					dc.IOThread = true
				}
				cfg.Disks[slot] = dc
				if b := d.Child("boot"); b != nil {
					o, _ := strconv.Atoi(b.Attr("order"))
					boots = append(boots, bootDev{o, slot})
				}
			case "interface":
				nc, ok, why := parseNIC(d)
				if !ok {
					note("interface %s preserved: %s", d.Child("mac").Attr("address"), why)
					continue
				}
				slot := fmt.Sprintf("net%d", netIdx)
				netIdx++
				cfg.Nets[slot] = nc
				if b := d.Child("boot"); b != nil {
					o, _ := strconv.Atoi(b.Attr("order"))
					boots = append(boots, bootDev{o, slot})
				}
			case "serial":
				port := d.Child("target").Attr("port")
				if port == "" {
					port = "0"
				}
				if tt := d.Child("target").Attr("type"); tt != "" && tt != "isa-serial" {
					note("serial port %s of type %s preserved", port, tt)
					continue
				}
				switch d.Attr("type") {
				case "pty":
					cfg.Serials["serial"+port] = "pty"
				case "unix":
					cfg.Serials["serial"+port] = "socket"
				default:
					note("serial port %s of type %s preserved", port, d.Attr("type"))
				}
			case "channel":
				if d.Child("target").Attr("name") == "org.qemu.guest_agent.0" {
					cfg.Agent.Enabled = true
				} else {
					note("channel %s preserved", d.Child("target").Attr("name"))
				}
			case "graphics":
				if d.Attr("type") != "vnc" {
					note("graphics of type %s preserved", d.Attr("type"))
					continue
				}
				cfg.Display.VNCListen = parseVNCListen(d)
			case "video":
				cfg.Display.Type = videoToDisplay(d.Child("model").Attr("type"))
			case "tpm":
				if be := d.Child("backend"); be != nil && be.Attr("type") == "emulator" {
					cfg.TPM = &api.TPMConfig{Version: be.Attr("version")}
				} else {
					note("tpm with %s backend preserved", d.Child("backend").Attr("type"))
				}
			case "filesystem":
				note("filesystem share %s -> %s (%s) preserved", d.Child("source").Attr("dir"), d.Child("target").Attr("dir"), d.Child("driver").Attr("type"))
			case "watchdog":
				note("watchdog %s (action %s) preserved", d.Attr("model"), d.Attr("action"))
			case "rng":
				note("rng %s preserved", d.Attr("model"))
			case "hostdev", "redirdev", "shmem", "iommu", "vsock", "panic", "memory", "smartcard", "parallel", "hub", "crypto", "pstore", "sound":
				note("%s device preserved", d.Name)
			case "emulator", "controller", "input", "memballoon", "console", "audio":
				// routine; libvirt regenerates or keeps them
			default:
				note("%s element preserved", d.Name)
			}
		}
	}
	if cfg.Display.Type == "" {
		if devs != nil && devs.Child("graphics") == nil && devs.Child("video") == nil {
			if _, ok := cfg.Serials["serial0"]; ok {
				cfg.Display.Type = "serial0"
			} else {
				cfg.Display.Type = "none"
			}
		}
	}
	if len(boots) > 0 {
		sort.Slice(boots, func(i, j int) bool { return boots[i].order < boots[j].order })
		for _, b := range boots {
			cfg.Boot.Order = append(cfg.Boot.Order, b.slot)
		}
	}
	for _, k := range []string{"seclabel", "resource", "clock", "pm", "sysinfo", "idmap", "keywrap", "launchSecurity", "qemu:commandline", "qemu:capabilities", "qemu:override", "perf", "numatune", "blkiotune", "memtune", "iothreads", "iothreadids", "defaultiothread"} {
		if dom.Child(k) != nil && (k == "qemu:commandline" || k == "launchSecurity" || k == "numatune" || k == "iothreads") {
			note("%s preserved", k)
		}
	}
	if len(cfg.Disks) == 0 {
		cfg.Disks = nil
	}
	if len(cfg.Nets) == 0 {
		cfg.Nets = nil
	}
	if len(cfg.Serials) == 0 {
		cfg.Serials = nil
	}
	return cfg, notes, nil
}

func parseMetadata(g *Node, cfg *api.VMConfig) {
	text := func(name string) string { return strings.TrimSpace(g.Child(mdPrefix + ":" + name).Str()) }
	if v, err := strconv.Atoi(text("vmid")); err == nil {
		cfg.VMID = api.VMID(v)
	}
	cfg.Node = text("node")
	if g.Child(mdPrefix+":onboot") != nil {
		cfg.Boot.OnBoot = text("onboot") == "true" || text("onboot") == "1"
	}
	if s := g.Child(mdPrefix + ":startup"); s != nil {
		cfg.Boot.Startup.Order, _ = strconv.Atoi(s.Attr("order"))
		cfg.Boot.Startup.Up, _ = strconv.Atoi(s.Attr("up"))
		cfg.Boot.Startup.Down, _ = strconv.Atoi(s.Attr("down"))
	}
	if t := text("tags"); t != "" {
		cfg.Tags = strings.Split(t, ";")
	}
	cfg.Protection = text("protection") == "true"
	cfg.Template = text("template") == "true"
	if g.Child(mdPrefix+":adopted") != nil {
		cfg.Libvirt.Adopted = text("adopted") == "true"
	}
}

// memKiB converts a <memory unit='..'> element to KiB.
func memKiB(n *Node) int64 {
	if n == nil {
		return 0
	}
	v, err := strconv.ParseInt(strings.TrimSpace(n.Text), 10, 64)
	if err != nil {
		return 0
	}
	mult := map[string]float64{
		"b": 1.0 / 1024, "bytes": 1.0 / 1024,
		"KB": 1000.0 / 1024, "k": 1, "KiB": 1,
		"MB": 1e6 / 1024, "M": 1024, "MiB": 1024,
		"GB": 1e9 / 1024, "G": 1024 * 1024, "GiB": 1024 * 1024,
		"TB": 1e12 / 1024, "T": 1024 * 1024 * 1024, "TiB": 1024 * 1024 * 1024,
	}
	unit := n.Attr("unit")
	if unit == "" {
		unit = "KiB"
	}
	m, ok := mult[unit]
	if !ok {
		m = 1
	}
	return int64(math.Round(float64(v) * m))
}

// scsiIOThread: SCSI disks use an IOThread when their virtio-scsi
// controller has one (render puts it there, not on the disk).
func scsiIOThread(devs *Node) bool {
	for _, c := range devs.Children("controller") {
		if c.Attr("type") == "scsi" && c.Child("driver").Attr("iothread") != "" {
			return true
		}
	}
	return false
}

func parseDisk(d *Node) (slot string, dc api.DiskConfig, ok bool, why string) {
	tgt := d.Child("target")
	if tgt == nil {
		return "", dc, false, "no target"
	}
	switch d.Attr("device") {
	case "disk", "", "cdrom":
	default:
		return "", dc, false, "device type " + d.Attr("device")
	}
	slot, ok = TargetSlot(tgt.Attr("dev"), tgt.Attr("bus"))
	if !ok {
		return "", dc, false, "bus " + tgt.Attr("bus") + " not modeled"
	}
	src := d.Child("source")
	switch d.Attr("type") {
	case "file", "":
		if src != nil && src.Attr("file") != "" {
			dc.Volume = api.PathStorage + ":" + src.Attr("file")
		}
	case "block":
		if src != nil && src.Attr("dev") != "" {
			dc.Volume = api.PathStorage + ":" + src.Attr("dev")
		}
	default:
		return "", dc, false, "source type " + d.Attr("type") + " not modeled"
	}
	if d.Attr("device") == "cdrom" {
		dc.Media = "cdrom"
		if dc.Volume == "" {
			dc.Volume = "none"
		}
	} else if dc.Volume == "" {
		return "", dc, false, "disk without source"
	}
	if drv := d.Child("driver"); drv != nil {
		dc.Format = drv.Attr("type")
		dc.Cache = drv.Attr("cache")
		dc.Discard = drv.Attr("discard") == "unmap"
		dc.AIO = drv.Attr("io")
		dc.IOThread = drv.Attr("iothread") != ""
	}
	dc.ReadOnly = d.Child("readonly") != nil && d.Attr("device") != "cdrom"
	dc.Serial = strings.TrimSpace(d.Child("serial").Str())
	if tgt.Attr("rotation_rate") == "1" {
		dc.SSD = true
	}
	if it := d.Child("iotune"); it != nil {
		l := &api.IOLimits{}
		l.ReadBps, _ = strconv.ParseInt(strings.TrimSpace(it.Child("read_bytes_sec").Str()), 10, 64)
		l.WriteBps, _ = strconv.ParseInt(strings.TrimSpace(it.Child("write_bytes_sec").Str()), 10, 64)
		l.ReadIOPS, _ = strconv.ParseInt(strings.TrimSpace(it.Child("read_iops_sec").Str()), 10, 64)
		l.WriteIOPS, _ = strconv.ParseInt(strings.TrimSpace(it.Child("write_iops_sec").Str()), 10, 64)
		if *l != (api.IOLimits{}) {
			dc.Limits = l
		}
	}
	if b := d.Child("boot"); b != nil {
		dc.BootIdx, _ = strconv.Atoi(b.Attr("order"))
	}
	return slot, dc, true, ""
}

func parseNIC(d *Node) (nc api.NICConfig, ok bool, why string) {
	src := d.Child("source")
	switch d.Attr("type") {
	case "network":
		nc.Network = src.Attr("network")
	case "bridge":
		nc.Network = src.Attr("bridge")
	default:
		return nc, false, "interface type " + d.Attr("type") + " not modeled"
	}
	nc.MAC = strings.ToLower(d.Child("mac").Attr("address"))
	nc.Model = d.Child("model").Attr("type")
	if nc.Model == "" {
		nc.Model = "virtio"
	}
	if l := d.Child("link"); l != nil && l.Attr("state") == "down" {
		nc.LinkDown = true
	}
	if bw := d.Child("bandwidth"); bw != nil {
		if in := bw.Child("inbound"); in != nil {
			kb, _ := strconv.ParseFloat(in.Attr("average"), 64)
			nc.RateMBps = math.Round(kb/1024*1000) / 1000
		}
	}
	if m := d.Child("mtu"); m != nil {
		nc.MTU, _ = strconv.Atoi(m.Attr("size"))
	}
	if drv := d.Child("driver"); drv != nil {
		nc.Queues, _ = strconv.Atoi(drv.Attr("queues"))
	}
	if v := d.Child("vlan"); v != nil {
		tags := v.Children("tag")
		if v.Attr("trunk") == "yes" {
			for _, t := range tags {
				id, _ := strconv.Atoi(t.Attr("id"))
				if t.Attr("nativeMode") != "" {
					nc.VLAN = id
				} else {
					nc.Trunks = append(nc.Trunks, id)
				}
			}
		} else if len(tags) > 0 {
			nc.VLAN, _ = strconv.Atoi(tags[0].Attr("id"))
		}
	}
	return nc, true, ""
}

// parseVNCListen returns "socket", "socket:/path", "addr", or "addr:port".
func parseVNCListen(g *Node) string {
	l := g.Child("listen")
	if l != nil && l.Attr("type") == "socket" {
		if p := l.Attr("socket"); p != "" {
			return "socket:" + p
		}
		return "socket"
	}
	addr := g.Attr("listen")
	if l != nil && l.Attr("address") != "" {
		addr = l.Attr("address")
	}
	if l != nil && l.Attr("type") == "none" {
		return "none"
	}
	if addr == "" {
		addr = "127.0.0.1"
	}
	if g.Attr("autoport") != "yes" && g.Attr("port") != "" && g.Attr("port") != "-1" {
		return addr + ":" + g.Attr("port")
	}
	return addr
}

func videoToDisplay(model string) string {
	switch model {
	case "vga", "":
		return "std"
	case "virtio":
		return "virtio"
	case "qxl":
		return "qxl"
	case "none":
		return "none"
	}
	return model
}

func displayToVideo(t string) string {
	switch t {
	case "std", "":
		return "vga"
	case "virtio":
		return "virtio"
	case "qxl":
		return "qxl"
	}
	return t
}

// ParseDomainXML is the exported parser (hypervisor.Driver.ParseXML).
func ParseDomainXML(doc string) (*api.VMConfig, []string, error) {
	n, err := ParseXML(doc)
	if err != nil {
		return nil, nil, err
	}
	return parseDomain(n)
}

// metadataVMID returns the VMID recorded in a domain's archmox metadata (0 if none).
func metadataVMID(dom *Node) api.VMID {
	g := dom.Child("metadata").Child(mdGuest)
	if g == nil {
		return 0
	}
	v, _ := strconv.Atoi(strings.TrimSpace(g.Child(mdPrefix + ":vmid").Str()))
	return api.VMID(v)
}

var _ = hypervisor.MetadataNS
