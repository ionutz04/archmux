// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package adopt

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
	"archmox.dev/archmox/internal/vm"
)

// Record is what one adoption created (store.KeyAdoptRecord); release
// undoes exactly this.
type Record struct {
	Kind      string    `json:"kind"` // vm | network
	Name      string    `json:"name"` // domain or network name
	VMID      api.VMID  `json:"vmid,omitempty"`
	UUID      string    `json:"uuid,omitempty"`
	BackupDir string    `json:"backup_dir"`
	At        time.Time `json:"at"`
	// Networks and Storages were registered/created by this adoption.
	Networks []string `json:"networks,omitempty"`
	Storages []string `json:"storages,omitempty"`
	// Handover: libvirt autostart was turned off (release turns it on again).
	Handover bool `json:"handover,omitempty"`
}

func (m *Module) recordKey(kind, name string) string { return store.KeyAdoptRecord(m.node, kind, name) }

func (m *Module) loadRecord(ctx context.Context, kind, name string) (*Record, error) {
	e, err := m.st().Get(ctx, m.recordKey(kind, name))
	if api.IsCode(err, api.CodeNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(e.Value, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func (m *Module) saveRecord(ctx context.Context, r *Record) error {
	name := r.Name
	if r.Kind == "vm" {
		name = strconv.Itoa(int(r.VMID))
	}
	b, _ := json.Marshal(r)
	_, err := m.st().Put(ctx, m.recordKey(r.Kind, name), b, store.AnyRevision)
	return err
}

func (m *Module) deleteRecord(ctx context.Context, kind, name string) error {
	err := m.st().Delete(ctx, m.recordKey(kind, name), store.AnyRevision)
	if api.IsCode(err, api.CodeNotFound) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------- handlers

// ScanResult is the body of GET /nodes/{node}/adopt/scan.
type ScanResult struct {
	Candidates []api.AdoptCandidate `json:"candidates"`
	HostChecks []Check              `json:"host_checks"`
}

func (m *Module) hScan(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	if err := m.checkNode(r); err != nil {
		return nil, err
	}
	res, err := m.scan(r.Context())
	if err != nil {
		return nil, err
	}
	m.writeReport(res)
	return res, nil
}

func (m *Module) scan(ctx context.Context) (*ScanResult, error) {
	res := &ScanResult{Candidates: []api.AdoptCandidate{}}
	lvnets, err := m.Host.Networks(ctx)
	if err != nil {
		return nil, err
	}
	doms, err := m.VM.Domains(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(doms, func(i, j int) bool { return doms[i].Name < doms[j].Name })
	for _, d := range doms {
		p, err := m.planVM(ctx, api.AdoptRequest{Kind: "vm", Name: d.Name}, lvnets)
		if err != nil {
			res.Candidates = append(res.Candidates, api.AdoptCandidate{Kind: "vm", Name: d.Name, UUID: d.UUID, State: string(d.State),
				Issues: []api.AdoptIssue{{Severity: sevBlocker, Message: err.Error()}}})
			continue
		}
		c := p.cand
		c.Config = nil
		if !c.Managed && !p.resume {
			c.VMID = 0 // proposed IDs are chosen in the adopt dialog / dry run
		}
		res.Candidates = append(res.Candidates, c)
	}
	for _, n := range lvnets {
		c, _, err := m.planNetwork(ctx, n.Name, lvnets)
		if err != nil {
			return nil, err
		}
		res.Candidates = append(res.Candidates, c)
	}
	if pools, err := m.Host.Pools(ctx); err == nil {
		var storages []api.StorageConfig
		if m.Storage != nil {
			storages, _ = m.Storage.List(ctx)
		}
		for _, p := range pools {
			res.Candidates = append(res.Candidates, poolCandidate(p, storages))
		}
	}
	res.HostChecks = m.hostChecks(ctx)
	return res, nil
}

// writeReport keeps the last scan next to the backups (best effort).
func (m *Module) writeReport(res *ScanResult) {
	if m.BackupDir == "" {
		return
	}
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return
	}
	if err := os.MkdirAll(m.BackupDir, 0o700); err != nil {
		return
	}
	tmp := filepath.Join(m.BackupDir, ".scan-report.json.tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(m.BackupDir, "scan-report.json"))
	}
}

func (m *Module) hBackups(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	if err := m.checkNode(r); err != nil {
		return nil, err
	}
	return m.listBackups()
}

func (m *Module) hAdopt(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	if err := m.checkNode(r); err != nil {
		return nil, err
	}
	var req api.AdoptRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	if req.Name == "" {
		return nil, api.BadRequest("name is required")
	}
	ctx := r.Context()
	switch req.Kind {
	case "vm":
		if err := r.Check("/vms", auth.VMAllocate); err != nil {
			return nil, err
		}
		lvnets, err := m.Host.Networks(ctx)
		if err != nil {
			return nil, err
		}
		p, err := m.planVM(ctx, req, lvnets)
		if err != nil {
			return nil, err
		}
		if req.DryRun {
			return p.cand, nil
		}
		if p.adopted {
			return nil, api.Conflict("domain %s is already adopted as VMID %d", req.Name, p.cand.VMID)
		}
		if b := blockers(p.cand.Issues); len(b) > 0 {
			return nil, api.Conflict("adoption of %s is blocked: %s", req.Name, strings.Join(b, "; "))
		}
		want := p.cand.VMID
		upid, err := m.tm().Start(ctx, tasks.Spec{Type: "adopt", ID: want.String(), User: r.Principal.ID()}, func(ctx context.Context, log tasks.Logger) error {
			return m.adoptVM(ctx, log, req, want)
		})
		if err != nil {
			return nil, err
		}
		return api.TaskRef{UPID: upid}, nil
	case "network":
		lvnets, err := m.Host.Networks(ctx)
		if err != nil {
			return nil, err
		}
		c, _, err := m.planNetwork(ctx, req.Name, lvnets)
		if err != nil {
			return nil, err
		}
		if req.DryRun {
			return c, nil
		}
		if c.Managed {
			return nil, api.Conflict("network %s is already adopted", req.Name)
		}
		if b := blockers(c.Issues); len(b) > 0 {
			return nil, api.Conflict("adoption of %s is blocked: %s", req.Name, strings.Join(b, "; "))
		}
		upid, err := m.tm().Start(ctx, tasks.Spec{Type: "adopt", ID: req.Name, User: r.Principal.ID()}, func(ctx context.Context, log tasks.Logger) error {
			return m.adoptNetwork(ctx, log, req.Name)
		})
		if err != nil {
			return nil, err
		}
		return api.TaskRef{UPID: upid}, nil
	default:
		return nil, api.BadRequest("kind must be vm or network")
	}
}

type releaseRequest struct {
	VMID    api.VMID `json:"vmid,omitempty"`
	Network string   `json:"network,omitempty"`
}

func (m *Module) hRelease(r *server.Request) (any, error) {
	if err := m.ready(); err != nil {
		return nil, err
	}
	if err := m.checkNode(r); err != nil {
		return nil, err
	}
	var req releaseRequest
	if err := r.Decode(&req); err != nil {
		return nil, err
	}
	ctx := r.Context()
	switch {
	case req.VMID != 0 && req.Network != "":
		return nil, api.BadRequest("give either vmid or network")
	case req.VMID != 0:
		if err := r.Check("/vms", auth.VMAllocate); err != nil {
			return nil, err
		}
		reg, err := m.registry()
		if err != nil {
			return nil, err
		}
		cfg, err := reg.Config(ctx, req.VMID)
		if err != nil {
			return nil, err
		}
		if !cfg.Libvirt.Adopted {
			return nil, api.Conflict("VM %d was not adopted (it is archmox-created); use DELETE to destroy it", req.VMID)
		}
		if cfg.Node != "" && cfg.Node != m.node {
			return nil, api.Conflict("VM %d is on node %s", req.VMID, cfg.Node)
		}
		spec := tasks.Spec{Type: "adoptrelease", ID: req.VMID.String(), User: r.Principal.ID(), VMID: req.VMID}
		switch cfg.Lock {
		case "":
			spec.Lock = api.LockAdopt
		case api.LockAdopt: // an interrupted adoption; release cleans it up
		default:
			return nil, api.Locked("VM %d is locked (%s)", req.VMID, cfg.Lock)
		}
		upid, err := m.tm().Start(ctx, spec, func(ctx context.Context, log tasks.Logger) error {
			return m.releaseVM(ctx, log, req.VMID)
		})
		if err != nil {
			return nil, err
		}
		return api.TaskRef{UPID: upid}, nil
	case req.Network != "":
		if m.Network == nil {
			return nil, api.Unavailable("no network module")
		}
		id, ok, err := m.Network.FindByLibvirtNetwork(ctx, req.Network)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, api.NotFound("libvirt network %s is not adopted", req.Network)
		}
		upid, err := m.tm().Start(ctx, tasks.Spec{Type: "adoptrelease", ID: req.Network, User: r.Principal.ID()}, func(ctx context.Context, log tasks.Logger) error {
			return m.releaseNetwork(ctx, log, id, req.Network)
		})
		if err != nil {
			return nil, err
		}
		return api.TaskRef{UPID: upid}, nil
	default:
		return nil, api.BadRequest("vmid or network is required")
	}
}

// ---------------------------------------------------------------- workers

// adoptVM is the adopt task of a domain (ARCHITECTURE §15.3). It is
// idempotent and resumable: an interrupted run is continued by adopting the
// domain again with the same VMID.
func (m *Module) adoptVM(ctx context.Context, log tasks.Logger, req api.AdoptRequest, want api.VMID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	reg, err := m.registry()
	if err != nil {
		return err
	}
	// 0. Backup, always first.
	backup, err := m.writeBackup(ctx, log)
	if err != nil {
		return err
	}
	log.Printf("rollback at any time: virsh define %s", filepath.Join(backup, "domain-"+req.Name+".inactive.xml"))
	log.Progress(0.2)

	// Re-plan with the reserved VMID; the world may have changed since the request.
	lvnets, err := m.Host.Networks(ctx)
	if err != nil {
		return err
	}
	req.VMID = want
	p, err := m.planVM(ctx, req, lvnets)
	if err != nil {
		return err
	}
	if p.adopted {
		log.Printf("domain %s is already adopted as VMID %d; nothing to do", req.Name, p.cand.VMID)
		return nil
	}
	if b := blockers(p.cand.Issues); len(b) > 0 {
		return api.Conflict("adoption blocked: %s", strings.Join(b, "; "))
	}
	for _, i := range p.cand.Issues {
		log.Printf("%s: %s", i.Severity, i.Message)
	}
	vmid := p.cand.VMID
	rec, err := m.loadRecord(ctx, "vm", vmid.String())
	if err != nil {
		return err
	}
	if rec == nil {
		rec = &Record{Kind: "vm", Name: req.Name, VMID: vmid, UUID: p.info.UUID}
	}
	rec.BackupDir, rec.At = backup, time.Now().UTC()

	// 1. Networks (store only).
	for _, name := range p.nets {
		var xml string
		for _, n := range lvnets {
			if n.Name == name {
				xml = n.InactiveXML
			}
		}
		if _, err := m.Network.RegisterLibvirt(ctx, name, xml); err != nil {
			return fmt.Errorf("register network %s: %w", name, err)
		}
		if !contains(rec.Networks, name) {
			rec.Networks = append(rec.Networks, name)
		}
		log.Printf("network: libvirt network %s registered (no libvirt change)", name)
	}
	// 2. Storage (store only), then map the disks with the real lookup.
	for _, s := range p.storages {
		if err := m.Storage.Ensure(ctx, s); err != nil {
			return fmt.Errorf("storage %s: %w", s.ID, err)
		}
		if !contains(rec.Storages, s.ID) {
			rec.Storages = append(rec.Storages, s.ID)
		}
		log.Printf("storage: %s (dir %s, nocow false) defined", s.ID, s.Path)
	}
	cfg := p.cfg
	slots := make([]string, 0, len(cfg.Disks))
	for slot := range cfg.Disks {
		slots = append(slots, slot)
	}
	sort.Strings(slots)
	for _, slot := range slots {
		dc := cfg.Disks[slot]
		if orig := targetPath(p.cand.Disks, slot); orig != "" && m.Storage != nil {
			// The plan predicted the volid; the storage layer decides.
			volid, ok, err := m.Storage.FindByPath(ctx, orig)
			switch {
			case err != nil:
				return fmt.Errorf("map disk %s: %w", slot, err)
			case ok:
				dc.Volume = volid
			case dc.Volume != api.PathStorage+":"+orig:
				log.Printf("warning: no storage holds %s; disk %s stays a path: volume", orig, slot)
				dc.Volume = api.PathStorage + ":" + orig
			}
			cfg.Disks[slot] = dc
		}
		log.Printf("disk %s: %s", slot, dc.Volume)
	}
	for slot, n := range cfg.Nets {
		log.Printf("nic %s: %s on %s", slot, n.MAC, n.Network)
	}
	log.Progress(0.4)

	// 3. VMID, config and base XML (lock "adopt").
	if !p.resume {
		if err := m.allocVMID(ctx, vmid, req.Name); err != nil {
			return err
		}
	}
	if err := m.saveRecord(ctx, rec); err != nil {
		return err
	}
	cfg.VMID, cfg.Node, cfg.Lock = vmid, m.node, api.LockAdopt
	cfg.Boot.OnBoot = p.info.Autostart || rec.Handover
	// The base XML is the persistent definition without archmox metadata
	// (a resumed run may already find the element in the domain).
	base := StripMetadata(p.inactive)
	if p.resume {
		// The documents of the interrupted run are replaced as a whole.
		if err := reg.Forget(ctx, vmid); err != nil {
			return fmt.Errorf("replace interrupted config: %w", err)
		}
	}
	if err := reg.Register(ctx, cfg, base); err != nil {
		return fmt.Errorf("store config: %w", err)
	}
	log.Printf("config and base XML of VMID %d stored (lock adopt)", vmid)
	log.Progress(0.6)

	// 4. The only libvirt write: the archmox metadata element.
	if err := m.VM.SetMetadata(ctx, req.Name, vmid); err != nil {
		return fmt.Errorf("write metadata: %w", err)
	}
	log.Printf("domain %s tagged with archmox metadata (persistent and live)", req.Name)

	// 5. Autostart policy.
	if req.HandOverAutostart && p.info.Autostart {
		rec.Handover = true
		if err := m.saveRecord(ctx, rec); err != nil {
			return err
		}
		if err := m.VM.SetAutostart(ctx, req.Name, false); err != nil {
			return fmt.Errorf("hand over autostart: %w", err)
		}
		log.Printf("libvirt autostart turned off; archmox starts the guest on boot")
	} else {
		log.Printf("libvirt autostart unchanged (%s)", onOff(p.info.Autostart))
	}

	// 6. Release the lock.
	if err := m.clearLock(ctx, vmid); err != nil {
		return fmt.Errorf("clear lock: %w", err)
	}
	log.Progress(0.9)
	m.verifyAdopted(ctx, log, req.Name, base, p.info.State)
	log.Printf("adopted %s as VMID %d", req.Name, vmid)
	return nil
}

// allocVMID reserves vmid through the cluster service (or the store, with
// the same key layout, when there is no cluster module).
func (m *Module) allocVMID(ctx context.Context, vmid api.VMID, name string) error {
	used, err := m.vmidUsed(ctx, vmid, name)
	if err != nil {
		return err
	}
	if !used {
		if _, err := m.st().Get(ctx, store.KeyVMIDIndex(int(vmid))); err == nil {
			return nil // reserved by an interrupted adoption of this domain
		}
	}
	if m.Cluster != nil {
		_, err := m.Cluster.AllocVMID(ctx, vmid, api.GuestQEMU, name, m.node)
		return err
	}
	b, _ := json.Marshal(api.GuestIndexEntry{VMID: vmid, Type: api.GuestQEMU, Node: m.node, Name: name})
	if _, err := m.st().Put(ctx, store.KeyVMIDIndex(int(vmid)), b, store.MustNotExist); err != nil {
		if api.IsCode(err, api.CodeConflict) {
			return api.Conflict("VMID %d is already in use", vmid)
		}
		return err
	}
	return nil
}

func (m *Module) releaseVMID(ctx context.Context, vmid api.VMID) error {
	if m.Cluster != nil {
		return m.Cluster.ReleaseVMID(ctx, vmid)
	}
	err := m.st().Delete(ctx, store.KeyVMIDIndex(int(vmid)), store.AnyRevision)
	if api.IsCode(err, api.CodeNotFound) {
		return nil
	}
	return err
}

// clearLock removes the "adopt" lock from the guest's config document by
// CAS, the same way the task manager releases guest locks.
func (m *Module) clearLock(ctx context.Context, vmid api.VMID) error {
	for range 5 {
		e, err := m.st().Get(ctx, store.KeyVM(int(vmid)))
		if err != nil {
			return err
		}
		doc := map[string]json.RawMessage{}
		if err := json.Unmarshal(e.Value, &doc); err != nil {
			return err
		}
		var cur string
		_ = json.Unmarshal(doc["lock"], &cur)
		if cur != api.LockAdopt {
			return nil
		}
		delete(doc, "lock")
		b, _ := json.Marshal(doc)
		_, err = m.st().Put(ctx, store.KeyVM(int(vmid)), b, e.Revision)
		if !api.IsCode(err, api.CodeConflict) {
			return err
		}
	}
	return api.Conflict("guest %d: concurrent config updates", vmid)
}

func targetPath(disks []api.AdoptDisk, slot string) string {
	for _, d := range disks {
		if d.Slot == slot {
			return d.Path
		}
	}
	return ""
}

var (
	archmoxMetadataRe = regexp.MustCompile(`(?s)\n[ \t]*<archmox:guest[ >].*?</archmox:guest>`)
	emptyMetadataRe   = regexp.MustCompile(`\n[ \t]*<metadata>\s*</metadata>`)
)

// StripMetadata removes the archmox <metadata> element (as libvirt formats
// it) from domain XML, and the <metadata> wrapper if nothing else is in it
// (libvirt adds the wrapper for a domain that had none and drops it again
// on removal). Used to prove that adoption changed nothing else.
func StripMetadata(doc string) string {
	if !archmoxMetadataRe.MatchString(doc) {
		return doc
	}
	return emptyMetadataRe.ReplaceAllString(archmoxMetadataRe.ReplaceAllString(doc, ""), "")
}

// verifyAdopted logs whether the persistent XML differs from the original
// only by the metadata element and that the domain kept its state.
func (m *Module) verifyAdopted(ctx context.Context, log tasks.Logger, name, before string, state0 api.GuestStatus) {
	after, err := m.VM.DomainXML(ctx, name, true)
	if err != nil {
		log.Printf("warning: cannot re-read the domain XML: %v", err)
		return
	}
	switch stripped := StripMetadata(after); {
	case stripped == before:
		log.Printf("verified: the persistent XML differs from the original only by the archmox metadata element")
	default:
		if eq, err := vm.CanonicalEqual(stripped, before); err == nil && eq {
			log.Printf("verified: the persistent XML is canonically equal to the original apart from the archmox metadata element")
		} else {
			log.Printf("warning: the persistent XML differs from the original beyond the metadata element; compare with virsh dumpxml --inactive %s", name)
		}
	}
	if d, err := m.findDomain(ctx, name); err == nil {
		if d.State != state0 {
			log.Printf("warning: domain state changed from %s to %s", state0, d.State)
		} else {
			log.Printf("verified: domain state unchanged (%s)", d.State)
		}
	}
}

// releaseVM undoes an adoption: metadata, autostart handover, archmox
// documents, VMID, and the networks/storages the adoption created.
func (m *Module) releaseVM(ctx context.Context, log tasks.Logger, vmid api.VMID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	reg, err := m.registry()
	if err != nil {
		return err
	}
	cfg, err := reg.Config(ctx, vmid)
	if err != nil {
		return err
	}
	rec, err := m.loadRecord(ctx, "vm", vmid.String())
	if err != nil {
		return err
	}
	name := cfg.Libvirt.DomainName
	if err := m.VM.RemoveMetadata(ctx, name); err != nil && !api.IsCode(err, api.CodeNotFound) {
		return fmt.Errorf("remove metadata: %w", err)
	}
	log.Printf("archmox metadata removed from %s", name)
	if rec != nil && rec.Handover {
		if err := m.VM.SetAutostart(ctx, name, true); err != nil && !api.IsCode(err, api.CodeNotFound) {
			return fmt.Errorf("restore autostart: %w", err)
		}
		log.Printf("libvirt autostart turned on again")
	}
	if err := reg.Forget(ctx, vmid); err != nil {
		return fmt.Errorf("delete config: %w", err)
	}
	if err := m.releaseVMID(ctx, vmid); err != nil {
		return fmt.Errorf("release VMID: %w", err)
	}
	log.Printf("config, base XML and VMID %d deleted; the domain is unmanaged again", vmid)
	if rec != nil {
		m.undoCreated(ctx, log, rec)
		if err := m.deleteRecord(ctx, "vm", vmid.String()); err != nil {
			return err
		}
		if rec.BackupDir != "" {
			if orig, err := backupFile(rec.BackupDir, "domain-"+name+".inactive.xml"); err == nil {
				if now, err := m.VM.DomainXML(ctx, name, true); err == nil {
					if now == orig {
						log.Printf("verified: the persistent XML is identical to the backup in %s", rec.BackupDir)
					} else {
						log.Printf("note: the persistent XML differs from the adoption backup (changed meanwhile?); full rollback: virsh define %s/domain-%s.inactive.xml", rec.BackupDir, name)
					}
				}
			}
		}
	}
	return nil
}

// undoCreated removes networks and storages an adoption created, unless
// something else uses them now.
func (m *Module) undoCreated(ctx context.Context, log tasks.Logger, rec *Record) {
	if nr, ok := m.Network.(networkRegistry); ok {
		for _, n := range rec.Networks {
			if other, _ := m.loadRecord(ctx, "network", n); other != nil {
				log.Printf("network %s was adopted on its own; kept", n)
				continue
			}
			if err := nr.UnregisterLibvirt(ctx, n); err != nil {
				log.Printf("network %s kept: %v", n, err)
			} else {
				log.Printf("network %s unregistered (libvirt unchanged)", n)
			}
		}
	}
	if sd, ok := m.Storage.(storageDeleter); ok {
		for _, s := range rec.Storages {
			if err := sd.Delete(ctx, s, ""); err != nil && !api.IsCode(err, api.CodeNotFound) {
				log.Printf("storage %s kept: %v", s, err)
			} else {
				log.Printf("storage definition %s removed (data untouched)", s)
			}
		}
	}
}

// adoptNetwork registers a libvirt network (store only).
func (m *Module) adoptNetwork(ctx context.Context, log tasks.Logger, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Network == nil {
		return api.Unavailable("no network module")
	}
	backup, err := m.writeBackup(ctx, log)
	if err != nil {
		return err
	}
	lvnets, err := m.Host.Networks(ctx)
	if err != nil {
		return err
	}
	var lv *network.LVNet
	for i := range lvnets {
		if lvnets[i].Name == name {
			lv = &lvnets[i]
		}
	}
	if lv == nil {
		return api.NotFound("no libvirt network named %s", name)
	}
	if err := m.saveRecord(ctx, &Record{Kind: "network", Name: name, UUID: lv.UUID, BackupDir: backup, At: time.Now().UTC()}); err != nil {
		return err
	}
	c, err := m.Network.RegisterLibvirt(ctx, name, lv.InactiveXML)
	if err != nil {
		return err
	}
	log.Printf("libvirt network %s registered as network %s (no libvirt change)", name, c.ID)
	log.Printf("rollback: archmox adopt release --network %s (the libvirt definition was never changed; backup: %s)", name, filepath.Join(backup, "net-"+name+".inactive.xml"))
	return nil
}

func (m *Module) releaseNetwork(ctx context.Context, log tasks.Logger, id, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	nr, ok := m.Network.(networkRegistry)
	if !ok {
		return api.NotSupported("the network module cannot unregister networks")
	}
	if err := nr.UnregisterLibvirt(ctx, id); err != nil {
		return err
	}
	if err := m.deleteRecord(ctx, "network", name); err != nil {
		return err
	}
	log.Printf("network %s unregistered; libvirt network %s unchanged", id, name)
	return nil
}
