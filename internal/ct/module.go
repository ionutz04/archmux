// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package ct is the LXC layer: API handlers for /nodes/{node}/lxc/...,
// lxc config generation, lifecycle via the lxc-* tools, templates, rootfs
// and mount points on archmox storages, console/exec. Owned by WP-ct.
//
// Design (ARCHITECTURE §10, decision D3):
//   - The source of truth is api.CTConfig in the store (store.KeyCT).
//     /var/lib/lxc/<vmid>/config is generated from it before every start
//     (renderLXCConfig); hand edits there are overwritten.
//   - Each container runs as archmox-ct@<vmid>.service (`lxc-start -F`),
//     started over systemd D-Bus (units.go). Containers survive daemon
//     restarts.
//   - Unprivileged by default: lxc.idmap maps 0..65535 to root's range in
//     /etc/subuid and /etc/subgid (subid.go adds a range when root has none).
//   - In-rootfs setup (hostname, network, DNS, password, SSH keys) runs on
//     the stopped rootfs before start (setup.go).
//   - Volumes live on archmox storages (storage.Manager). Snapshots, clones,
//     resize and move go through the storage manager and are refused with
//     not_supported where the storage can't do them.
//   - Changes to a running CT that can't be applied live are kept in
//     store.KeyCTPending (the full desired config) and applied at next start.
//
// Console protocol (termproxy/ws): package termws, shared with the VM
// serial console, the node shell and the web UI (binary frames = terminal
// bytes; client text frames = JSON {"type":"resize"|"ping",...}).
package ct

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/cluster"
	"archmox.dev/archmox/internal/container"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/storage"
	"archmox.dev/archmox/internal/store"
)

type Module struct {
	server.NopModule
	Storage storage.Manager
	Network network.Resolver
	Cluster cluster.Service
	driver  *Driver

	deps     *server.Deps
	log      *slog.Logger
	node     string
	lxc      *lxcTool
	subids   *subIDs
	tickets  *ticketStore
	disabled string // non-empty: why the module is unavailable

	// HTTPClient and IndexURL are used by the template index (tests override).
	templates *templateIndex

	// rootfsMu serializes mounts of image rootfs for setup.
	rootfsMu sync.Mutex
}

func NewModule(st storage.Manager, nw network.Resolver, cl cluster.Service) *Module {
	m := &Module{NopModule: server.NopModule{ModName: "ct"}, Storage: st, Network: nw, Cluster: cl}
	m.driver = &Driver{m: m}
	return m
}

// Driver returns the container.Driver. It is usable after Init.
func (m *Module) Driver() container.Driver { return m.driver }

// Options let tests replace host interfaces.
type Options struct {
	Runner  Runner
	Units   Units
	SubUID  string
	SubGID  string
	LXCPath string
}

// WithOptions overrides host integration (tests). Call before Init.
func (m *Module) WithOptions(o Options) *Module {
	m.lxc = &lxcTool{Path: o.LXCPath, Run: o.Runner, Units: o.Units}
	m.subids = &subIDs{UIDFile: o.SubUID, GIDFile: o.SubGID}
	return m
}

func (m *Module) Init(ctx context.Context, d *server.Deps) error {
	m.deps = d
	m.log = server.Logger(d).With("module", "ct")
	m.node = d.Node
	lxcPath := "/var/lib/lxc"
	indexURL := ""
	if d.Config != nil {
		if d.Config.LXC.Path != "" {
			lxcPath = d.Config.LXC.Path
		}
		indexURL = d.Config.LXC.TemplateIndex
	}
	if m.lxc == nil {
		m.lxc = &lxcTool{Path: lxcPath, Run: ExecRunner{}, Units: &systemdUnits{LXCPath: lxcPath}}
		if _, err := os.Stat("/usr/bin/lxc-start"); err != nil {
			m.disabled = "lxc is not installed (pacman -S lxc lxcfs)"
			m.log.Warn("containers disabled", "reason", m.disabled)
		}
	}
	if m.lxc.Path == "" {
		m.lxc.Path = lxcPath
	}
	if m.subids == nil {
		m.subids = &subIDs{UIDFile: "/etc/subuid", GIDFile: "/etc/subgid"}
	}
	m.tickets = newTicketStore()
	m.templates = newTemplateIndex(indexURL)
	if m.Storage == nil {
		m.log.Warn("storage manager not available; container create/delete/snapshot routes return 503 until WP-storage is wired")
	}
	if m.Network == nil {
		m.log.Warn("network resolver not available; NIC network IDs are used as host bridge names")
	}
	if d.Apply != nil {
		d.Apply.Register(&reconciler{m: m})
	}
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	if u, ok := m.lxc.Units.(*systemdUnits); ok {
		u.Close()
	}
	return nil
}

// ready returns an error when containers can't be managed on this host.
func (m *Module) ready() error {
	if m.deps == nil {
		return api.Unavailable("ct module not initialised")
	}
	if m.disabled != "" {
		return api.Unavailable("containers unavailable: %s", m.disabled)
	}
	return nil
}

func (m *Module) needStorage() error {
	if err := m.ready(); err != nil {
		return err
	}
	if m.Storage == nil {
		return api.Unavailable("storage manager not available")
	}
	return nil
}

// ---------------------------------------------------------------- routes

func (m *Module) Routes(r server.Router) {
	vm := "/vms/{vmid}"
	add := func(method, pattern string, perm server.Perm, summary string, h server.Handler) {
		r.Add(server.Route{Method: method, Pattern: pattern, Perm: perm, NodeLocal: true, Summary: summary, Handler: m.guard(h)})
	}
	p := func(path string, privs ...auth.Priv) server.Perm { return server.Perm{Path: path, Privs: privs} }

	add("GET", "/nodes/{node}/lxc", server.Perm{}, "list containers (filtered by VM.Audit)", m.listCTs)
	add("POST", "/nodes/{node}/lxc", p("/vms", auth.VMAllocate), "create a container from a template", m.createCT)
	add("DELETE", "/nodes/{node}/lxc/{vmid}", p(vm, auth.VMAllocate), "destroy a container and its volumes", m.deleteCT)
	add("GET", "/nodes/{node}/lxc/{vmid}/config", p(vm, auth.VMAudit), "container config", m.getConfig)
	add("PUT", "/nodes/{node}/lxc/{vmid}/config", p(vm, auth.VMConfigOptions), "update container config", m.putConfig)
	add("GET", "/nodes/{node}/lxc/{vmid}/pending", p(vm, auth.VMAudit), "changes applied at next start", m.getPending)
	add("GET", "/nodes/{node}/lxc/{vmid}/status/current", p(vm, auth.VMAudit), "container runtime status", m.getStatus)
	add("POST", "/nodes/{node}/lxc/{vmid}/status/{action}", p(vm, auth.VMPowerMgmt), "start|stop|shutdown|reboot|suspend|resume", m.power)
	add("POST", "/nodes/{node}/lxc/{vmid}/resize", p(vm, auth.VMConfigDisk), "grow rootfs or a mount point", m.resize)
	add("POST", "/nodes/{node}/lxc/{vmid}/move_volume", p(vm, auth.VMConfigDisk), "move a volume to another storage", m.moveVolume)
	add("POST", "/nodes/{node}/lxc/{vmid}/clone", p(vm, auth.VMClone), "clone a container", m.clone)
	add("POST", "/nodes/{node}/lxc/{vmid}/template", p(vm, auth.VMAllocate), "convert to template", m.toTemplate)
	add("GET", "/nodes/{node}/lxc/{vmid}/snapshot", p(vm, auth.VMAudit), "list snapshots", m.listSnapshots)
	add("POST", "/nodes/{node}/lxc/{vmid}/snapshot", p(vm, auth.VMSnapshot), "create a snapshot", m.createSnapshot)
	add("DELETE", "/nodes/{node}/lxc/{vmid}/snapshot/{snapname}", p(vm, auth.VMSnapshot), "delete a snapshot", m.deleteSnapshot)
	add("POST", "/nodes/{node}/lxc/{vmid}/snapshot/{snapname}/rollback", p(vm, auth.VMSnapshotRollback), "roll back to a snapshot", m.rollbackSnapshot)
	add("POST", "/nodes/{node}/lxc/{vmid}/termproxy", p(vm, auth.VMConsole), "console ticket", m.consoleTicket)
	add("POST", "/nodes/{node}/lxc/{vmid}/unlock", server.Perm{RootOnly: true}, "clear the guest lock", m.unlock)
	add("GET", "/nodes/{node}/aplinfo", server.Perm{}, "downloadable container templates", m.listTemplates)
	add("POST", "/nodes/{node}/aplinfo", server.Perm{}, "download a container template", m.downloadTemplate)
	r.Add(server.Route{
		Method: "GET", Pattern: "/nodes/{node}/lxc/{vmid}/termproxy/ws", NodeLocal: true, Raw: true,
		Summary: "console WebSocket (one-time ticket)", Handler: m.consoleWS,
	})
}

// guard returns 503 while the module is disabled.
func (m *Module) guard(h server.Handler) server.Handler {
	return func(r *server.Request) (any, error) {
		if err := m.ready(); err != nil {
			return nil, err
		}
		return h(r)
	}
}

// ---------------------------------------------------------------- store helpers

func digest(rev uint64) string { return fmt.Sprintf("%x", rev) }

// loadCT reads a container config. A CT that belongs to another node is
// reported as not found here (requests are forwarded by node name).
func (m *Module) loadCT(ctx context.Context, vmid api.VMID) (api.CTConfig, uint64, error) {
	e, err := m.deps.Store.Get(ctx, store.KeyCT(int(vmid)))
	if err != nil {
		if api.IsCode(err, api.CodeNotFound) {
			return api.CTConfig{}, 0, api.NotFound("CT %d not found", vmid)
		}
		return api.CTConfig{}, 0, err
	}
	var c api.CTConfig
	if err := json.Unmarshal(e.Value, &c); err != nil {
		return api.CTConfig{}, 0, fmt.Errorf("CT %d config: %w", vmid, err)
	}
	if c.Node != "" && c.Node != m.node {
		return api.CTConfig{}, 0, api.NotFound("CT %d is on node %s", vmid, c.Node)
	}
	c.Digest = digest(e.Revision)
	return c, e.Revision, nil
}

func (m *Module) saveCT(ctx context.Context, c api.CTConfig, expectRev uint64) (uint64, error) {
	c.Digest = ""
	c.OSTemplate = "" // create only, never stored
	b, err := json.Marshal(c)
	if err != nil {
		return 0, err
	}
	rev, err := m.deps.Store.Put(ctx, store.KeyCT(int(c.VMID)), b, expectRev)
	if err == nil {
		m.publish("guest.config", c.VMID, nil)
	}
	return rev, err
}

// updateCT applies fn to the current config with CAS retries. fn must keep
// the lock field unless it means to change it.
func (m *Module) updateCT(ctx context.Context, vmid api.VMID, fn func(*api.CTConfig) error) (api.CTConfig, error) {
	for i := 0; i < 5; i++ {
		c, rev, err := m.loadCT(ctx, vmid)
		if err != nil {
			return c, err
		}
		if err := fn(&c); err != nil {
			return c, err
		}
		nrev, err := m.saveCT(ctx, c, rev)
		if api.IsCode(err, api.CodeConflict) {
			continue
		}
		c.Digest = digest(nrev)
		return c, err
	}
	return api.CTConfig{}, api.Conflict("CT %d config changed concurrently", vmid)
}

func (m *Module) loadPending(ctx context.Context, vmid api.VMID) (*api.CTConfig, uint64, error) {
	e, err := m.deps.Store.Get(ctx, store.KeyCTPending(int(vmid)))
	if api.IsCode(err, api.CodeNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var c api.CTConfig
	if err := json.Unmarshal(e.Value, &c); err != nil {
		return nil, 0, err
	}
	return &c, e.Revision, nil
}

func (m *Module) publish(typ string, vmid api.VMID, data any) {
	if m.deps == nil || m.deps.Events == nil {
		return
	}
	ev := api.Event{Type: typ, Node: m.node, ID: "lxc/" + vmid.String()}
	if data != nil {
		if b, err := json.Marshal(data); err == nil {
			ev.Data = b
		}
	}
	m.deps.Events.Publish(ev)
}

// ---------------------------------------------------------------- resolution

// resolveVolume maps a volid (or an absolute host path for bind mounts).
func (m *Module) resolveVolume(ctx context.Context, vol string) (volSpec, error) {
	if strings.HasPrefix(vol, "/") {
		return volSpec{Path: filepath.Clean(vol), Kind: "bind"}, nil
	}
	if m.Storage == nil {
		return volSpec{}, api.Unavailable("storage manager not available")
	}
	path, format, err := m.Storage.Path(ctx, vol)
	if err != nil {
		return volSpec{}, err
	}
	v := volSpec{Path: path}
	fi, err := os.Stat(path)
	switch {
	case format == "subvol" || format == "dir" || (err == nil && fi.IsDir()):
		v.Kind = kindDir
	case err == nil && isBlockDevice(fi):
		v.Kind = kindBlock
	default:
		v.Kind = kindLoop
	}
	return v, nil
}

// resolveBridge maps an archmox network ID to the host bridge.
func (m *Module) resolveBridge(ctx context.Context, id string) (string, error) {
	if m.Network != nil {
		a, err := m.Network.Resolve(ctx, id)
		if err != nil {
			return "", err
		}
		if a.Bridge == "" {
			return "", api.BadRequest("network %s has no bridge device", id)
		}
		return a.Bridge, nil
	}
	if !api.NetworkIDRe.MatchString(id) {
		return "", api.BadRequest("invalid network %q", id)
	}
	if _, err := os.Stat("/sys/class/net/" + id + "/bridge"); err != nil {
		return "", api.BadRequest("network %s: no such bridge (network resolver not available)", id)
	}
	return id, nil
}

// renderFor resolves everything a config references and renders it.
func (m *Module) renderFor(ctx context.Context, c api.CTConfig) (string, renderInput, error) {
	in := renderInput{CT: c}
	root, err := m.resolveVolume(ctx, c.RootFS.Volume)
	if err != nil {
		return "", in, fmt.Errorf("rootfs: %w", err)
	}
	if root.Kind == "bind" {
		return "", in, api.BadRequest("rootfs must be a storage volume")
	}
	in.RootFS = root
	for _, slot := range sortedSlots(c.MountPoints) {
		mp := c.MountPoints[slot]
		v, err := m.resolveVolume(ctx, mp.Volume)
		if err != nil {
			return "", in, fmt.Errorf("%s: %w", slot, err)
		}
		if v.Kind == kindLoop {
			return "", in, api.NotSupported("%s: image-file mount points are not supported; use a directory or block storage", slot)
		}
		in.Mounts = append(in.Mounts, mountSpec{Slot: slot, Source: v.Path, Kind: v.Kind, Target: mp.Path, ReadOnly: mp.ReadOnly})
	}
	for _, slot := range sortedSlots(c.Nets) {
		n := c.Nets[slot]
		idx := slotIndex(slot)
		br, err := m.resolveBridge(ctx, n.Network)
		if err != nil {
			return "", in, fmt.Errorf("%s: %w", slot, err)
		}
		name := n.Name
		if name == "" {
			name = fmt.Sprintf("eth%d", idx)
		}
		in.Nets = append(in.Nets, netSpec{Index: idx, Slot: slot, Name: name, Bridge: br, MAC: n.MAC, MTU: n.MTU, VLAN: n.VLAN, Pair: vethName(c.VMID, idx)})
	}
	if c.Unprivileged {
		im, err := m.subids.Ensure()
		if err != nil {
			return "", in, fmt.Errorf("subuid/subgid: %w", err)
		}
		in.IDMap = &im
	}
	return renderLXCConfig(in), in, nil
}

// writeLXCConfig writes /var/lib/lxc/<vmid>/config atomically.
func (m *Module) writeLXCConfig(vmid api.VMID, text string) error {
	dir := filepath.Join(m.lxc.Path, vmid.String())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".config.tmp")
	if err := os.WriteFile(tmp, []byte(text), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "config"))
}

// rootOwner is the host uid/gid of the container's root user.
func rootOwner(in renderInput) (int, int) {
	if in.IDMap != nil {
		return in.IDMap.UIDBase, in.IDMap.GIDBase
	}
	return 0, 0
}
