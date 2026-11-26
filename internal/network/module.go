// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package network

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

// Options override host access for tests. Zero values select the real host.
type Options struct {
	Host     *HostInfo
	Libvirt  Libvirt
	Backend  Backend
	Runner   Runner
	StateDir string // where the pending-apply record lives (default <state_dir>/network)
}

// Module serves /nodes/{node}/network/... and implements Resolver.
type Module struct {
	server.NopModule
	opts Options

	mu   sync.Mutex // serialises mutations and apply
	deps *server.Deps
	node string
	st   store.Store
	log  *slog.Logger

	host    *HostInfo
	lv      Libvirt
	run     Runner
	docker  *DockerCompat
	ufw     *UFW
	backend Backend
	beOnce  sync.Once

	applyTimeout time.Duration
	stateDir     string
	active       *activeApply

	stop context.CancelFunc
	wg   sync.WaitGroup
}

func NewModule() *Module { return NewModuleWith(Options{}) }

// NewModuleWith builds the module with test doubles.
func NewModuleWith(o Options) *Module {
	return &Module{NopModule: server.NopModule{ModName: "network"}, opts: o}
}

// Resolver returns the network resolver. It is usable once Init has run.
func (m *Module) Resolver() Resolver { return m }

func (m *Module) Init(ctx context.Context, d *server.Deps) error {
	m.deps = d
	m.node = d.Node
	m.st = d.Store
	m.log = server.Logger(d).With("module", "network")
	m.host = m.opts.Host
	if m.host == nil {
		m.host = DefaultHostInfo()
	}
	m.run = m.opts.Runner
	if m.run == nil {
		m.run = ExecRunner{}
	}
	m.lv = m.opts.Libvirt
	if m.lv == nil {
		sock := ""
		if d.Config != nil {
			sock = d.Config.Libvirt.Socket
		}
		m.lv = NewLibvirt(sock)
	}
	m.applyTimeout = 120 * time.Second
	mode := "auto"
	if d.Config != nil {
		if t := d.Config.Network.ApplyTimeout.D(); t > 0 {
			m.applyTimeout = t
		}
		if d.Config.Network.DockerCompat != "" {
			mode = d.Config.Network.DockerCompat
		}
	}
	m.docker = &DockerCompat{Mode: mode, Run: m.run, Exists: func(n string) bool { _, ok := m.host.Link(n); return ok }}
	m.ufw = &UFW{Run: m.run}
	if d.Config != nil {
		m.ufw.Mode = d.Config.Network.UFWAllowBridges
	}
	m.stateDir = m.opts.StateDir
	if m.stateDir == "" && d.Config != nil {
		m.stateDir = d.Config.StateFile("network")
	}
	if d.Apply != nil {
		d.Apply.Register(&reconciler{m: m})
	}
	return nil
}

// hostBackend picks the backend lazily (D-Bus probing is not done in Init).
func (m *Module) hostBackend(ctx context.Context) (Backend, error) {
	m.beOnce.Do(func() {
		if m.opts.Backend != nil {
			m.backend = m.opts.Backend
			return
		}
		want := "auto"
		if m.deps.Config != nil {
			want = m.deps.Config.Network.Backend
		}
		nm := NewNMBackend(m.host)
		nd := NewNetworkdBackend(m.host, m.run)
		switch want {
		case "networkmanager":
			m.backend = nm
		case "networkd":
			m.backend = nd
		default:
			if nm.Available(ctx) {
				m.backend = nm
			} else if nd.Available(ctx) {
				m.backend = nd
			}
		}
	})
	if m.backend == nil {
		return nil, api.NotSupported("no network backend: neither NetworkManager nor systemd-networkd is active")
	}
	return m.backend, nil
}

func (m *Module) Start(ctx context.Context) error {
	cctx, cancel := context.WithCancel(context.Background())
	m.stop = cancel
	if err := m.recoverApply(ctx); err != nil {
		m.log.Error("network: reverting unconfirmed apply after restart failed", "err", err)
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.dockerLoop(cctx)
	}()
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	if m.stop != nil {
		m.stop()
	}
	m.wg.Wait()
	return nil
}

// dockerLoop re-adds the DOCKER-USER rules periodically: a ufw reload or
// Docker restart can flush the chain.
func (m *Module) dockerLoop(ctx context.Context) {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.mu.Lock()
			st, err := m.load(ctx)
			if err == nil {
				err = m.docker.Sync(ctx, bridgesOf(appliedConfigs(st)), nil)
			}
			m.mu.Unlock()
			if err != nil {
				m.log.Warn("network: DOCKER-USER sync", "err", err)
			}
		}
	}
}

func appliedConfigs(s *netState) map[string]api.NetworkConfig {
	out := map[string]api.NetworkConfig{}
	for id, a := range s.applied {
		if isHostType(a.cfg.Type) {
			out[id] = a.cfg
		}
	}
	return out
}

func bridgesOf(cfgs map[string]api.NetworkConfig) []string {
	var out []string
	for _, id := range sortedKeys(cfgs) {
		if cfgs[id].Type == api.NetBridge {
			out = append(out, id)
		}
	}
	return out
}

func (m *Module) publish(id string) {
	if m.deps == nil || m.deps.Events == nil {
		return
	}
	m.deps.Events.Publish(api.Event{Type: "network.pending", Node: m.node, ID: "network/" + m.node + "/" + id})
}

func (m *Module) ready() error {
	if m.st == nil {
		return api.Unavailable("network module not initialised")
	}
	return nil
}

func (m *Module) busy() error {
	if m.active != nil {
		return api.Conflict("network apply %s is awaiting confirmation until %s", m.active.id, m.active.revertAt.Format(time.RFC3339))
	}
	return nil
}

// ---------------------------------------------------------------- views

// view returns all networks of the node: physical NICs, archmox host
// interfaces (with pending changes), and libvirt networks (managed and
// discovered).
func (m *Module) view(ctx context.Context) ([]api.NetworkConfig, error) {
	st, err := m.load(ctx)
	if err != nil {
		return nil, err
	}
	out := m.host.PhysicalConfigs(m.node)
	ids := map[string]bool{}
	for id := range st.applied {
		ids[id] = true
	}
	for id := range st.pending {
		ids[id] = true
	}
	live := map[string]LVNet{}
	lvErr := error(nil)
	var lvList []LVNet
	if m.lv != nil {
		lvList, lvErr = m.lv.ListNetworks(ctx)
		for _, n := range lvList {
			live[n.Name] = n
		}
	}
	for _, id := range sortedKeys(ids) {
		c, exists, pending := st.effective(id)
		if !exists && !pending {
			continue
		}
		c.Node = m.node
		if a, ok := st.applied[id]; ok {
			c.Digest = digest(a.rev)
		}
		if p, ok := st.pending[id]; ok {
			c.Digest = digest(p.rev)
			c.Pending = true
		}
		if c.Type == api.NetLibvirt {
			m.decorateLibvirt(&c, live)
		} else if l, ok := m.host.Link(c.ID); ok {
			c.Active = l.Up || len(l.Addrs) > 0
		}
		out = append(out, c)
	}
	for _, n := range lvList {
		if _, managed := st.applied[n.Name]; managed {
			continue
		}
		if m.storedLibvirtID(st, n.Name) != "" {
			continue
		}
		c := api.NetworkConfig{ID: n.Name, Node: m.node, Type: api.NetLibvirt, Autostart: n.Autostart, Active: n.Active,
			Comments: "discovered libvirt network (not managed by archmox)"}
		if lv, _, err := ParseLibvirtNetwork(n.XML); err == nil {
			c.Libvirt = lv
		}
		out = append(out, c)
	}
	if lvErr != nil {
		m.log.Debug("network: libvirt unavailable", "err", lvErr)
	}
	return out, nil
}

func (m *Module) storedLibvirtID(st *netState, name string) string {
	for id, a := range st.applied {
		if a.cfg.Type == api.NetLibvirt && a.cfg.Libvirt != nil && a.cfg.Libvirt.Name == name {
			return id
		}
	}
	return ""
}

func (m *Module) decorateLibvirt(c *api.NetworkConfig, live map[string]LVNet) {
	name := c.ID
	if c.Libvirt != nil && c.Libvirt.Name != "" {
		name = c.Libvirt.Name
	}
	n, ok := live[name]
	if !ok {
		c.Active = false
		return
	}
	c.Active = n.Active
	c.Autostart = n.Autostart
	adopted := c.Libvirt != nil && c.Libvirt.Adopted
	if lv, _, err := ParseLibvirtNetwork(n.XML); err == nil {
		lv.Adopted = adopted
		c.Libvirt = lv
	}
	if n.Active && n.InactiveXML != n.XML {
		a, _, err1 := ParseLibvirtNetwork(n.XML)
		b, _, err2 := ParseLibvirtNetwork(n.InactiveXML)
		if err1 == nil && err2 == nil {
			aj, _ := json.Marshal(a)
			bj, _ := json.Marshal(b)
			if string(aj) != string(bj) {
				c.Pending = true
			}
		}
	}
}

func (m *Module) get(ctx context.Context, id string) (api.NetworkConfig, error) {
	all, err := m.view(ctx)
	if err != nil {
		return api.NetworkConfig{}, err
	}
	for _, c := range all {
		if c.ID == id {
			return c, nil
		}
	}
	return api.NetworkConfig{}, api.NotFound("network %s not found on node %s", id, m.node)
}

// guestsUsing lists guests on this node whose NICs reference id.
func (m *Module) guestsUsing(ctx context.Context, id string) ([]string, error) {
	var out []string
	for _, prefix := range []string{"/guests/qemu/", "/guests/lxc/"} {
		ents, err := m.st.List(ctx, prefix)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if len(e.Key) < 7 || e.Key[len(e.Key)-7:] != "/config" {
				continue
			}
			var g struct {
				VMID int    `json:"vmid"`
				Node string `json:"node"`
				Nets map[string]struct {
					Network string `json:"network"`
				} `json:"nets"`
			}
			if json.Unmarshal(e.Value, &g) != nil || (g.Node != "" && g.Node != m.node) {
				continue
			}
			for _, n := range g.Nets {
				if n.Network == id {
					out = append(out, fmt.Sprint(g.VMID))
					break
				}
			}
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- host interface changes

// putPending records a pending change (create/update/delete) for a host interface.
func (m *Module) putPending(ctx context.Context, st *netState, id string, doc pendingDoc, expectDigest string) error {
	expect := uint64(store.MustNotExist)
	if p, ok := st.pending[id]; ok {
		expect = p.rev
	}
	if expectDigest != "" {
		cur := ""
		if p, ok := st.pending[id]; ok {
			cur = digest(p.rev)
		} else if a, ok := st.applied[id]; ok {
			cur = digest(a.rev)
		}
		if cur != expectDigest {
			return api.Conflict("digest mismatch for network %s (modified concurrently)", id)
		}
	}
	// A pending change that results in the applied config is dropped.
	if a, ok := st.applied[id]; ok && doc.Action == "update" {
		aj, _ := json.Marshal(stripStatus(a.cfg))
		dj, _ := json.Marshal(stripStatus(doc.Config))
		if string(aj) == string(dj) {
			if _, ok := st.pending[id]; ok {
				return m.st.Delete(ctx, keyPending(m.node, id), expect)
			}
			return nil
		}
	}
	doc.Config = stripStatus(doc.Config)
	doc.Config.Node = m.node
	b, _ := json.Marshal(doc)
	_, err := m.st.Put(ctx, keyPending(m.node, id), b, expect)
	if err == nil {
		m.publish(id)
	}
	return err
}

// createHost adds a pending bridge/bond/vlan.
func (m *Module) createHost(ctx context.Context, c api.NetworkConfig, takeover bool) error {
	st, err := m.load(ctx)
	if err != nil {
		return err
	}
	if _, exists, _ := st.effective(c.ID); exists {
		return api.Conflict("network %s already exists", c.ID)
	}
	if a, ok := st.applied[c.ID]; ok && !isHostType(a.cfg.Type) {
		return api.Conflict("network %s already exists", c.ID)
	}
	all := st.desiredHost()
	all[c.ID] = c
	if f := m.validator(st, all).validate(c, takeover); f != nil {
		return api.Validation(f)
	}
	action := "create"
	if _, ok := st.applied[c.ID]; ok {
		action = "update" // re-create of a pending delete
	}
	return m.putPending(ctx, st, c.ID, pendingDoc{Action: action, Config: c, Takeover: takeover}, "")
}

func (m *Module) validator(st *netState, all map[string]api.NetworkConfig) *hostValidator {
	v := newHostValidator(m.host, st.appliedHost(), all)
	if b, err := m.hostBackend(context.Background()); err == nil {
		if b.Name() == "networkd" {
			v.foreignVLANParentNeedsTakeover = true
		}
		if fc, ok := b.(foreignConnChecker); ok {
			v.foreignConn = func(iface string) string { return fc.ForeignConnection(context.Background(), iface) }
		}
	}
	return v
}

// updateHost records a pending update of a host interface.
func (m *Module) updateHost(ctx context.Context, st *netState, id string, patch map[string]json.RawMessage, del []string, takeover bool, digestIn string) (bool, error) {
	cur, exists, _ := st.effective(id)
	if !exists {
		return false, api.NotFound("network %s not found", id)
	}
	next, err := overlay(cur, patch, del)
	if err != nil {
		return false, err
	}
	if next.ID != id || next.Type != cur.Type {
		return false, api.BadRequest("id and type cannot be changed")
	}
	next.ManagedBy = cur.ManagedBy
	if len(fieldChanges(cur, next, nil)) == 0 {
		return false, nil
	}
	all := st.desiredHost()
	all[id] = next
	if f := m.validator(st, all).validate(next, takeover); f != nil {
		return false, api.Validation(f)
	}
	action := "update"
	if p, ok := st.pending[id]; ok && p.doc.Action == "create" {
		action = "create"
	}
	return true, m.putPending(ctx, st, id, pendingDoc{Action: action, Config: next, Takeover: takeover}, digestIn)
}

// deleteHost marks a host interface for deletion (pending).
func (m *Module) deleteHost(ctx context.Context, st *netState, id string) error {
	cur, exists, _ := st.effective(id)
	if !exists {
		return api.NotFound("network %s not found", id)
	}
	if users, err := m.guestsUsing(ctx, id); err != nil {
		return err
	} else if len(users) > 0 {
		return api.Conflict("network %s is used by guests %v", id, users)
	}
	// Refuse if another desired interface depends on it.
	for oid, o := range st.desiredHost() {
		if oid == id {
			continue
		}
		for _, p := range append(append([]string{}, o.BridgePorts...), o.Slaves...) {
			if p == id {
				return api.Conflict("network %s is a port of %s", id, oid)
			}
		}
		if o.Type == api.NetVLAN && o.VLANRawDevice == id {
			return api.Conflict("network %s is the raw device of VLAN %s", id, oid)
		}
	}
	if _, applied := st.applied[id]; !applied {
		// only pending: drop the pending create
		p := st.pending[id]
		err := m.st.Delete(ctx, keyPending(m.node, id), p.rev)
		if err == nil {
			m.publish(id)
		}
		return err
	}
	return m.putPending(ctx, st, id, pendingDoc{Action: "delete", Config: cur}, "")
}

// revertPending discards all pending host changes.
func (m *Module) revertPending(ctx context.Context) error {
	st, err := m.load(ctx)
	if err != nil {
		return err
	}
	for _, id := range sortedKeys(st.pending) {
		if err := m.st.Delete(ctx, keyPending(m.node, id), st.pending[id].rev); err != nil && !api.IsCode(err, api.CodeNotFound) {
			return err
		}
		m.publish(id)
	}
	return nil
}

// ---------------------------------------------------------------- libvirt networks

func lvName(c api.NetworkConfig) string {
	if c.Libvirt != nil && c.Libvirt.Name != "" {
		return c.Libvirt.Name
	}
	return c.ID
}

// createLibvirt defines (and starts) a new archmox-created libvirt network.
func (m *Module) createLibvirt(ctx context.Context, c api.NetworkConfig) error {
	if f := validateLibvirt(c); f != nil {
		return api.Validation(f)
	}
	st, err := m.load(ctx)
	if err != nil {
		return err
	}
	if _, exists, _ := st.effective(c.ID); exists {
		return api.Conflict("network %s already exists", c.ID)
	}
	if _, err := m.lv.GetNetwork(ctx, c.ID); err == nil {
		return api.Conflict("libvirt network %s already exists (adopt it instead)", c.ID)
	} else if !api.IsCode(err, api.CodeNotFound) {
		return err
	}
	if br := c.Libvirt.Bridge; br != "" {
		if _, ok := m.host.Link(br); ok {
			return api.Validation(map[string]string{"libvirt.bridge": "interface " + br + " already exists"})
		}
	}
	lv := *c.Libvirt
	lv.Name = c.ID
	if err := m.lv.DefineNetwork(ctx, RenderLibvirtNetwork(c.ID, lv)); err != nil {
		return err
	}
	undo := func() { _ = m.lv.UndefineNetwork(context.Background(), c.ID) }
	if err := m.lv.SetNetworkAutostart(ctx, c.ID, c.Autostart); err != nil {
		undo()
		return err
	}
	if err := m.lv.StartNetwork(ctx, c.ID); err != nil {
		undo()
		return err
	}
	n, err := m.lv.GetNetwork(ctx, c.ID)
	if err != nil {
		return err
	}
	parsed, _, err := ParseLibvirtNetwork(n.InactiveXML)
	if err != nil {
		return err
	}
	c.Libvirt = parsed
	c.Node = m.node
	c = stripStatus(c)
	cb, _ := json.Marshal(c)
	xb, _ := json.Marshal(n.InactiveXML)
	if _, err := m.st.Txn(ctx, []store.Op{
		{Key: store.KeyNetwork(m.node, c.ID), Value: cb, ExpectRev: store.MustNotExist},
		{Key: store.KeyNetworkBaseXML(m.node, c.ID), Value: xb, ExpectRev: store.AnyRevision},
	}); err != nil {
		_ = m.lv.StopNetwork(context.Background(), c.ID)
		undo()
		return err
	}
	if br := c.Libvirt.Bridge; br != "" {
		if err := m.ufw.Allow(ctx, br); err != nil {
			m.log.Warn("network: ufw allow for new libvirt network", "network", c.ID, "bridge", br, "err", err)
		}
	}
	m.publish(c.ID)
	return nil
}

// ownedLibvirt returns the live network if archmox created it (metadata
// marker present); adopted and discovered networks are read-only here.
func (m *Module) ownedLibvirt(ctx context.Context, st *netState, id string) (api.NetworkConfig, LVNet, error) {
	a, ok := st.applied[id]
	if !ok || a.cfg.Type != api.NetLibvirt {
		if _, err := m.lv.GetNetwork(ctx, id); err == nil {
			return api.NetworkConfig{}, LVNet{}, api.Conflict("libvirt network %s is not managed by archmox (read-only; adopt it first)", id)
		}
		return api.NetworkConfig{}, LVNet{}, api.NotFound("network %s not found", id)
	}
	if a.cfg.Libvirt != nil && a.cfg.Libvirt.Adopted {
		return api.NetworkConfig{}, LVNet{}, api.Conflict("libvirt network %s is adopted; it is read-only until released", id)
	}
	n, err := m.lv.GetNetwork(ctx, lvName(a.cfg))
	if err != nil {
		return api.NetworkConfig{}, LVNet{}, err
	}
	if _, created, err := ParseLibvirtNetwork(n.InactiveXML); err != nil || !created {
		return api.NetworkConfig{}, LVNet{}, api.Conflict("libvirt network %s lacks the archmox metadata marker; refusing to modify it", id)
	}
	return a.cfg, n, nil
}

func (m *Module) updateLibvirt(ctx context.Context, st *netState, id string, patch map[string]json.RawMessage, del []string, digestIn string) (bool, error) {
	cur, n, err := m.ownedLibvirt(ctx, st, id)
	if err != nil {
		return false, err
	}
	if digestIn != "" && digestIn != digest(st.applied[id].rev) {
		return false, api.Conflict("digest mismatch for network %s", id)
	}
	next, err := overlay(cur, patch, del)
	if err != nil {
		return false, err
	}
	if next.ID != id || next.Type != api.NetLibvirt {
		return false, api.BadRequest("id and type cannot be changed")
	}
	if next.Libvirt != nil {
		next.Libvirt.Name = lvName(cur)
	}
	if f := validateLibvirt(next); f != nil {
		return false, api.Validation(f)
	}
	if len(fieldChanges(cur, next, nil)) == 0 {
		return false, nil
	}
	newXML, err := MergeLibvirtNetwork(n.InactiveXML, *next.Libvirt)
	if err != nil {
		return false, err
	}
	if newXML != n.InactiveXML {
		if err := m.lv.DefineNetwork(ctx, newXML); err != nil {
			return false, err
		}
		// Restart only when no guest is attached; otherwise the change is
		// pending until the network restarts.
		if n.Active && libvirtConnections(n.XML) == 0 {
			if err := m.lv.StopNetwork(ctx, lvName(cur)); err != nil {
				return false, err
			}
			if err := m.lv.StartNetwork(ctx, lvName(cur)); err != nil {
				return false, err
			}
		}
	}
	if next.Autostart != cur.Autostart {
		if err := m.lv.SetNetworkAutostart(ctx, lvName(cur), next.Autostart); err != nil {
			return false, err
		}
	}
	n2, err := m.lv.GetNetwork(ctx, lvName(cur))
	if err != nil {
		return false, err
	}
	if parsed, _, err := ParseLibvirtNetwork(n2.InactiveXML); err == nil {
		next.Libvirt = parsed
	}
	next.ManagedBy = cur.ManagedBy
	next = stripStatus(next)
	next.Node = m.node
	cb, _ := json.Marshal(next)
	xb, _ := json.Marshal(n2.InactiveXML)
	if _, err := m.st.Txn(ctx, []store.Op{
		{Key: store.KeyNetwork(m.node, id), Value: cb, ExpectRev: st.applied[id].rev},
		{Key: store.KeyNetworkBaseXML(m.node, id), Value: xb, ExpectRev: store.AnyRevision},
	}); err != nil {
		return false, err
	}
	m.publish(id)
	return true, nil
}

// libvirtConnections reads <network connections='N'> from live XML.
func libvirtConnections(x string) int {
	root, err := parseXML(x)
	if err != nil {
		return 0
	}
	var n int
	fmt.Sscan(root.attr("connections"), &n)
	return n
}

func (m *Module) deleteLibvirt(ctx context.Context, st *netState, id string) error {
	cur, n, err := m.ownedLibvirt(ctx, st, id)
	if err != nil {
		return err
	}
	if users, err := m.guestsUsing(ctx, id); err != nil {
		return err
	} else if len(users) > 0 {
		return api.Conflict("network %s is used by guests %v", id, users)
	}
	if c := libvirtConnections(n.XML); c > 0 {
		return api.Conflict("libvirt network %s has %d attached interfaces", id, c)
	}
	if n.Active {
		if err := m.lv.StopNetwork(ctx, lvName(cur)); err != nil {
			return err
		}
	}
	if err := m.lv.UndefineNetwork(ctx, lvName(cur)); err != nil && !api.IsCode(err, api.CodeNotFound) {
		return err
	}
	ops := []store.Op{{Key: store.KeyNetwork(m.node, id), ExpectRev: store.AnyRevision}}
	if _, ok := st.baseXML[id]; ok {
		ops = append(ops, store.Op{Key: store.KeyNetworkBaseXML(m.node, id), ExpectRev: store.AnyRevision})
	}
	if _, err := m.st.Txn(ctx, ops); err != nil {
		return err
	}
	if cur.Libvirt != nil && cur.Libvirt.Bridge != "" {
		if err := m.ufw.Remove(ctx, cur.Libvirt.Bridge); err != nil {
			m.log.Warn("network: ufw rule of deleted libvirt network", "network", id, "bridge", cur.Libvirt.Bridge, "err", err)
		}
	}
	m.publish(id)
	return nil
}
