// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package adopt

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/hypervisor"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/store"
)

// LibvirtImagesDir is libvirt's default image directory. Disks in it map to
// the dir storage LibvirtImagesID, which adoption creates when missing
// (ARCHITECTURE §11.2, §15.3 step 2).
const (
	LibvirtImagesDir = "/var/lib/libvirt/images"
	LibvirtImagesID  = "libvirt-images"
)

const (
	sevInfo    = "info"
	sevWarning = "warning"
	sevBlocker = "blocker"
)

// vmPlan is the full adoption plan of one domain. cand is what the API
// returns; the rest is what the worker needs.
type vmPlan struct {
	cand     api.AdoptCandidate
	info     hypervisor.DomainInfo
	cfg      *api.VMConfig // mapped config (VMID filled)
	inactive string        // persistent XML at planning time (base XML)
	storages []api.StorageConfig
	nets     []string // libvirt networks to register
	resume   bool     // a previous adoption of this domain was interrupted
	adopted  bool     // fully adopted already
}

func (p *vmPlan) issue(sev, format string, args ...any) {
	p.cand.Issues = append(p.cand.Issues, api.AdoptIssue{Severity: sev, Message: fmt.Sprintf(format, args...)})
}

func blockers(issues []api.AdoptIssue) []string {
	var out []string
	for _, i := range issues {
		if i.Severity == sevBlocker {
			out = append(out, i.Message)
		}
	}
	return out
}

// guestMeta is the archmox metadata element found in a domain's XML.
type guestMeta struct {
	Present bool
	VMID    api.VMID
	Node    string
	Cluster string
}

// readMetadata extracts the archmox <metadata> element by namespace (the
// prefix may differ from "archmox").
func readMetadata(doc string) guestMeta {
	var gm guestMeta
	dec := xml.NewDecoder(strings.NewReader(doc))
	depth, in := 0, -1
	field := ""
	for {
		tok, err := dec.Token()
		if err == io.EOF || err != nil {
			return gm
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if in < 0 && t.Name.Space == hypervisor.MetadataNS && t.Name.Local == "guest" {
				in = depth
				gm.Present = true
			} else if in > 0 && depth == in+1 {
				field = t.Name.Local
			}
		case xml.EndElement:
			if depth == in {
				return gm
			}
			depth--
			field = ""
		case xml.CharData:
			if in < 0 || field == "" {
				continue
			}
			v := strings.TrimSpace(string(t))
			switch field {
			case "vmid":
				n, _ := strconv.Atoi(v)
				gm.VMID = api.VMID(n)
			case "node":
				gm.Node = v
			case "cluster":
				gm.Cluster = v
			}
		}
	}
}

// existingGuest returns the stored config of a domain on this node, if any.
func (m *Module) existingGuest(ctx context.Context, domain string) (*api.VMConfig, error) {
	ents, err := m.st().List(ctx, store.PrefixGuests+"qemu/")
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Key, "/config") {
			continue
		}
		var c api.VMConfig
		if json.Unmarshal(e.Value, &c) != nil {
			continue
		}
		if c.Libvirt.DomainName == domain && (c.Node == "" || c.Node == m.node) {
			return &c, nil
		}
	}
	return nil, nil
}

// vmidUsed reports whether a VMID is reserved cluster-wide by anything
// other than an interrupted adoption of domain on this node.
func (m *Module) vmidUsed(ctx context.Context, vmid api.VMID, domain string) (bool, error) {
	e, err := m.st().Get(ctx, store.KeyVMIDIndex(int(vmid)))
	if api.IsCode(err, api.CodeNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var g api.GuestIndexEntry
	if json.Unmarshal(e.Value, &g) == nil && g.Type == api.GuestQEMU && g.Name == domain && g.Node == m.node {
		if _, err := m.st().Get(ctx, store.KeyVM(int(vmid))); api.IsCode(err, api.CodeNotFound) {
			return false, nil // reserved by an adoption that stopped before storing the config
		}
	}
	return true, nil
}

// nextVMID returns the lowest free VMID of the node's range without
// reserving it (the plan; the worker reserves it).
func (m *Module) nextVMID(ctx context.Context) (api.VMID, error) {
	lo, hi := 100, 999999
	if c := m.deps.Config; c != nil && c.Node.VMIDRange[0] > 0 {
		lo, hi = c.Node.VMIDRange[0], c.Node.VMIDRange[1]
	}
	ents, err := m.st().List(ctx, "/cluster/vmids/")
	if err != nil {
		return 0, err
	}
	used := map[api.VMID]bool{}
	for _, e := range ents {
		var g api.GuestIndexEntry
		if json.Unmarshal(e.Value, &g) == nil {
			used[g.VMID] = true
		}
	}
	for v := lo; v <= hi; v++ {
		if !used[api.VMID(v)] {
			return api.VMID(v), nil
		}
	}
	return 0, api.Conflict("no free VMID in range %d..%d", lo, hi)
}

func (m *Module) clusterID() string {
	if m.Cluster == nil {
		return ""
	}
	return m.Cluster.LocalID()
}

func (m *Module) findDomain(ctx context.Context, name string) (hypervisor.DomainInfo, error) {
	doms, err := m.VM.Domains(ctx)
	if err != nil {
		return hypervisor.DomainInfo{}, err
	}
	for _, d := range doms {
		if d.Name == name {
			return d, nil
		}
	}
	return hypervisor.DomainInfo{}, api.NotFound("no libvirt domain named %s", name)
}

var topLevelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+~-]{0,250}\.(qcow2|raw|img|vmdk|iso)$`)

var storageIDClean = regexp.MustCompile(`[^a-z0-9_.-]+`)

// planVM builds the adoption plan of a domain. It only reads.
func (m *Module) planVM(ctx context.Context, req api.AdoptRequest, lvnets []network.LVNet) (*vmPlan, error) {
	info, err := m.findDomain(ctx, req.Name)
	if err != nil {
		return nil, err
	}
	p := &vmPlan{info: info}
	p.cand = api.AdoptCandidate{Kind: "vm", Name: info.Name, UUID: info.UUID, State: string(info.State), Autostart: info.Autostart}
	if !info.Persistent {
		p.issue(sevBlocker, "domain %s is transient (not defined); define it persistently first", info.Name)
		return p, nil
	}
	x, err := m.VM.DomainXML(ctx, info.Name, true)
	if err != nil {
		return nil, err
	}
	p.inactive = x
	cfg, notes, err := m.VM.ParseXML(x)
	if err != nil {
		p.issue(sevBlocker, "cannot parse the domain XML: %v", err)
		return p, nil
	}
	p.cfg = cfg

	// Existing archmox state: metadata in the domain, config in the store.
	md := readMetadata(x)
	existing, err := m.existingGuest(ctx, info.Name)
	if err != nil {
		return nil, err
	}
	if md.Present && md.Cluster != "" && m.clusterID() != "" && md.Cluster != m.clusterID() {
		p.issue(sevBlocker, "domain carries archmox metadata of another cluster (%s)", md.Cluster)
	}
	switch {
	case existing != nil && existing.Lock == "" && md.Present && md.VMID == existing.VMID:
		p.adopted = true
		p.cand.Managed = true
		p.cand.VMID = existing.VMID
	case existing != nil:
		p.resume = true
		p.cand.VMID = existing.VMID
		p.issue(sevWarning, "an earlier adoption as VMID %d did not finish; adopting again resumes it", existing.VMID)
		if req.VMID != 0 && req.VMID != existing.VMID {
			p.issue(sevBlocker, "domain is partially adopted as VMID %d; resume with that VMID or release it first", existing.VMID)
		}
	case md.Present:
		p.issue(sevWarning, "domain carries archmox metadata (VMID %d) but has no archmox config; it is replaced", md.VMID)
	}

	// VMID
	if p.cand.VMID == 0 {
		p.cand.VMID = req.VMID
		if req.VMID != 0 {
			if req.VMID < api.MinVMID || req.VMID > api.MaxVMID {
				p.issue(sevBlocker, "VMID %d is out of range %d..%d", req.VMID, api.MinVMID, api.MaxVMID)
			} else if used, err := m.vmidUsed(ctx, req.VMID, info.Name); err != nil {
				return nil, err
			} else if used {
				p.issue(sevBlocker, "VMID %d is already in use", req.VMID)
			}
		} else if v, err := m.nextVMID(ctx); err == nil {
			p.cand.VMID = v
		} else {
			p.issue(sevBlocker, "%v", err)
		}
	}
	cfg.VMID = p.cand.VMID
	cfg.Node = m.node
	cfg.Libvirt.Adopted = true
	cfg.ManagedBy = api.ManagedByAdopt
	cfg.Boot.OnBoot = info.Autostart

	// Snapshots
	if m.Host != nil {
		if n, ext, err := m.Host.Snapshots(ctx, info.Name); err != nil {
			p.issue(sevWarning, "cannot read the snapshot list: %v", err)
		} else if ext {
			p.issue(sevBlocker, "domain has external snapshots (%d snapshots); merge them first", n)
		} else if n > 0 {
			p.issue(sevInfo, "%d internal snapshot(s) stay in libvirt; archmox does not list them", n)
		}
	}

	if err := m.mapDisks(ctx, p, req); err != nil {
		return nil, err
	}
	if err := m.mapNICs(ctx, p, lvnets); err != nil {
		return nil, err
	}

	// State and autostart
	if info.State == api.StatusRunning {
		p.issue(sevInfo, "domain is running; adoption does not restart or redefine it")
	}
	switch {
	case info.Autostart && req.HandOverAutostart:
		p.issue(sevInfo, "libvirt autostart is turned off; archmox starts the guest on boot (boot.onboot)")
	case info.Autostart:
		p.issue(sevInfo, "libvirt autostart stays on; boot.onboot mirrors it")
	}
	for _, n := range notes {
		p.issue(sevInfo, "preserved: %s", n)
	}
	cfg.Lock = ""
	p.cand.Config = cfg
	return p, nil
}

// mapDisks proposes a volid for every disk (ARCHITECTURE §15.3 step 2).
func (m *Module) mapDisks(ctx context.Context, p *vmPlan, req api.AdoptRequest) error {
	var existing []api.StorageConfig
	if m.Storage != nil {
		l, err := m.Storage.List(ctx)
		if err != nil {
			return err
		}
		existing = l
	}
	storageByID := map[string]api.StorageConfig{}
	for _, s := range existing {
		storageByID[s.ID] = s
	}
	planned := map[string]string{} // dir -> planned storage id
	plan := func(dir, id string) string {
		if pid, ok := planned[dir]; ok {
			return pid
		}
		base := id
		for i := 2; ; i++ {
			_, taken := storageByID[id]
			used := false
			for _, v := range planned {
				used = used || v == id
			}
			if !taken && !used {
				break
			}
			id = fmt.Sprintf("%s-%d", base, i)
		}
		planned[dir] = id
		f := false
		p.storages = append(p.storages, api.StorageConfig{ID: id, Type: api.StorageDir, Path: dir, NoCoW: &f, ManagedBy: api.ManagedByAdopt,
			Content: []api.ContentType{api.ContentImages, api.ContentISO}})
		p.cand.CreateStorages = append(p.cand.CreateStorages, id)
		return id
	}
	slots := make([]string, 0, len(p.cfg.Disks))
	for s := range p.cfg.Disks {
		slots = append(slots, s)
	}
	sort.Strings(slots)
	for _, slot := range slots {
		d := p.cfg.Disks[slot]
		ad := api.AdoptDisk{Slot: slot, Target: targetOf(p.inactive, d.Volume), VolID: d.Volume}
		path, isPath := strings.CutPrefix(d.Volume, api.PathStorage+":")
		if !isPath {
			p.cand.Disks = append(p.cand.Disks, ad)
			continue
		}
		ad.Path = path
		volid, ok := "", false
		if m.Storage != nil {
			var err error
			if volid, ok, err = m.Storage.FindByPath(ctx, path); err != nil {
				return err
			}
		}
		dir, file := filepath.Split(path)
		dir = filepath.Clean(dir)
		switch {
		case ok:
		case strings.HasPrefix(path, "/dev/"):
			p.issue(sevBlocker, "disk %s is the block device %s, which is outside every storage", slot, path)
		case !topLevelName.MatchString(file):
			p.issue(sevWarning, "disk %s (%s) stays a path: volume: the file name is not a storage volume name", slot, path)
		case dir == LibvirtImagesDir:
			if s, exists := storageByID[LibvirtImagesID]; exists && filepath.Clean(s.Path) != LibvirtImagesDir {
				p.issue(sevWarning, "storage %s exists with path %s; disk %s stays a path: volume", LibvirtImagesID, s.Path, slot)
				break
			}
			volid, ok = plan(dir, LibvirtImagesID)+":"+file, true
		case req.CreateStorage:
			id := "adopt-" + strings.Trim(storageIDClean.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "-"), "-.")
			if !api.StorageIDRe.MatchString(id) {
				id = "adopt-images"
			}
			volid, ok = plan(dir, id)+":"+file, true
		default:
			p.issue(sevWarning, "disk %s (%s) stays a path: volume (snapshot, move and resize stay disabled until it is in a storage; create_storage creates one)", slot, path)
		}
		if ok {
			ad.VolID = volid
			ad.Storage, _, _ = strings.Cut(volid, ":")
			d.Volume = volid
			p.cfg.Disks[slot] = d
		}
		p.cand.Disks = append(p.cand.Disks, ad)
	}
	return nil
}

// targetOf finds the target dev of the disk whose source is volume.
func targetOf(doc, volume string) string {
	path, ok := strings.CutPrefix(volume, api.PathStorage+":")
	if !ok {
		return ""
	}
	var d struct {
		Disks []struct {
			Source struct {
				File string `xml:"file,attr"`
				Dev  string `xml:"dev,attr"`
			} `xml:"source"`
			Target struct {
				Dev string `xml:"dev,attr"`
			} `xml:"target"`
		} `xml:"devices>disk"`
	}
	if xml.Unmarshal([]byte(doc), &d) != nil {
		return ""
	}
	for _, x := range d.Disks {
		if x.Source.File == path || x.Source.Dev == path {
			return x.Target.Dev
		}
	}
	return ""
}

// mapNICs maps interfaces to archmox networks; libvirt networks that are
// not registered yet are registered by the adoption (step 1).
func (m *Module) mapNICs(ctx context.Context, p *vmPlan, lvnets []network.LVNet) error {
	byName := map[string]network.LVNet{}
	for _, n := range lvnets {
		byName[n.Name] = n
	}
	slots := make([]string, 0, len(p.cfg.Nets))
	for s := range p.cfg.Nets {
		slots = append(slots, s)
	}
	sort.Strings(slots)
	for _, slot := range slots {
		nc := p.cfg.Nets[slot]
		an := api.AdoptNIC{Slot: slot, MAC: nc.MAC, Source: nc.Network}
		if lv, isNet := byName[nc.Network]; isNet {
			id, ok := "", false
			if m.Network != nil {
				var err error
				if id, ok, err = m.Network.FindByLibvirtNetwork(ctx, nc.Network); err != nil {
					return err
				}
			}
			if !ok {
				id = nc.Network
				if !lv.Persistent {
					p.issue(sevBlocker, "NIC %s uses the transient libvirt network %s", slot, nc.Network)
				} else if !contains(p.nets, nc.Network) {
					p.nets = append(p.nets, nc.Network)
					p.cand.RegisterNetworks = append(p.cand.RegisterNetworks, nc.Network)
				}
			}
			an.Network = id
			nc.Network = id
		} else {
			id, ok := "", false
			if m.Network != nil {
				var err error
				if id, ok, err = m.Network.FindByBridge(ctx, nc.Network); err != nil {
					return err
				}
			}
			if ok {
				an.Network = id
				nc.Network = id
			} else {
				p.issue(sevWarning, "NIC %s is on bridge %s, which is not an archmox network; it keeps working, but editing it needs one", slot, nc.Network)
			}
		}
		p.cfg.Nets[slot] = nc
		p.cand.Nets = append(p.cand.Nets, an)
	}
	return nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// planNetwork builds the candidate of a libvirt network.
func (m *Module) planNetwork(ctx context.Context, name string, lvnets []network.LVNet) (api.AdoptCandidate, *network.LVNet, error) {
	var lv *network.LVNet
	for i := range lvnets {
		if lvnets[i].Name == name {
			lv = &lvnets[i]
		}
	}
	if lv == nil {
		return api.AdoptCandidate{}, nil, api.NotFound("no libvirt network named %s", name)
	}
	c := api.AdoptCandidate{Kind: "network", Name: lv.Name, UUID: lv.UUID, State: "inactive", Autostart: lv.Autostart}
	if lv.Active {
		c.State = "active"
	}
	if m.Network != nil {
		id, ok, err := m.Network.FindByLibvirtNetwork(ctx, name)
		if err != nil {
			return c, lv, err
		}
		c.Managed = ok && id != ""
	}
	if !lv.Persistent {
		c.Issues = append(c.Issues, api.AdoptIssue{Severity: sevBlocker, Message: "network is transient (not defined)"})
	}
	if !api.NetworkIDRe.MatchString(name) {
		c.Issues = append(c.Issues, api.AdoptIssue{Severity: sevBlocker, Message: "network name is not a valid archmox network ID"})
	}
	c.Issues = append(c.Issues, api.AdoptIssue{Severity: sevInfo, Message: "registered as a libvirt network; nothing changes in libvirt (no ufw rule is added)"})
	return c, lv, nil
}

// poolCandidate describes a libvirt storage pool (scan only).
func poolCandidate(p Pool, storages []api.StorageConfig) api.AdoptCandidate {
	c := api.AdoptCandidate{Kind: "storage", Name: p.Name, State: "inactive"}
	if p.Active {
		c.State = "active"
	}
	for _, s := range storages {
		if p.Path != "" && filepath.Clean(s.Path) == filepath.Clean(p.Path) {
			c.Managed = true
			c.Issues = append(c.Issues, api.AdoptIssue{Severity: sevInfo, Message: "path " + p.Path + " is storage " + s.ID})
		}
	}
	if !c.Managed {
		msg := "libvirt pools are not used by archmox"
		if p.Path != "" {
			msg += "; adopting a VM with disks in " + p.Path + " creates a dir storage on that path"
		}
		c.Issues = append(c.Issues, api.AdoptIssue{Severity: sevInfo, Message: msg})
	}
	return c
}
