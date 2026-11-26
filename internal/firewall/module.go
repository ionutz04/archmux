// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

// Package firewall compiles archmox firewall rules (cluster, node, guest
// levels, security groups, IP sets) into nftables tables "inet archmox" and
// "bridge archmox". It never flushes or edits tables it does not own (ufw,
// Docker, libvirt keep theirs). It is off unless firewall.enabled is set in
// archmox.yaml AND the cluster option "enable" is on. Owned by WP-net.
package firewall

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/network"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
)

// Options override host access for tests.
type Options struct {
	Table  string         // default "archmox"; tests use "archmox_test"
	Runner network.Runner // nft, journalctl
	// Enabled overrides archmox.yaml firewall.enabled when non-nil.
	Enabled *bool
	// ManagementCIDRs overrides archmox.yaml firewall.management_cidrs when non-nil.
	ManagementCIDRs []string
	// GuestNICs overrides the guest NIC discovery (tests).
	GuestNICs func(ctx context.Context) (map[int][]GuestNIC, error)
}

type Module struct {
	server.NopModule
	opts Options

	mu     sync.Mutex
	deps   *server.Deps
	node   string
	st     store.Store
	log    *slog.Logger
	run    network.Runner
	table  string
	loaded bool

	stop context.CancelFunc
	wg   sync.WaitGroup
}

func NewModule() *Module { return NewModuleWith(Options{}) }

func NewModuleWith(o Options) *Module {
	return &Module{NopModule: server.NopModule{ModName: "firewall"}, opts: o}
}

func (m *Module) Init(_ context.Context, d *server.Deps) error {
	m.deps, m.node, m.st = d, d.Node, d.Store
	m.log = server.Logger(d).With("module", "firewall")
	m.run = m.opts.Runner
	if m.run == nil {
		m.run = network.ExecRunner{}
	}
	m.table = m.opts.Table
	if m.table == "" {
		m.table = "archmox"
	}
	return nil
}

func (m *Module) cfgEnabled() bool {
	if m.opts.Enabled != nil {
		return *m.opts.Enabled
	}
	return m.deps.Config != nil && m.deps.Config.Firewall.Enabled
}

func (m *Module) mgmtCIDRs() []string {
	if m.opts.ManagementCIDRs != nil {
		return m.opts.ManagementCIDRs
	}
	if m.deps.Config != nil {
		return m.deps.Config.Firewall.ManagementCIDRs
	}
	return nil
}

func (m *Module) Start(ctx context.Context) error {
	if m.st == nil {
		return nil
	}
	cctx, cancel := context.WithCancel(context.Background())
	m.stop = cancel
	if err := m.Reload(ctx); err != nil {
		m.log.Error("firewall: initial load failed", "err", err)
	}
	var chans []<-chan store.Event
	for _, p := range []string{store.PrefixFirewall, store.PrefixGuests, store.PrefixNetwork + m.node + "/"} {
		ch, err := m.st.Watch(cctx, p)
		if err != nil {
			cancel()
			return err
		}
		chans = append(chans, ch)
	}
	trigger := make(chan struct{}, 1)
	for _, ch := range chans {
		m.wg.Add(1)
		go func(ch <-chan store.Event) {
			defer m.wg.Done()
			for range ch {
				select {
				case trigger <- struct{}{}:
				default:
				}
			}
		}(ch)
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			select {
			case <-cctx.Done():
				return
			case <-trigger:
			}
			// debounce bursts of store writes
			select {
			case <-cctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			if err := m.Reload(cctx); err != nil {
				m.log.Error("firewall: reload failed", "err", err)
			}
		}
	}()
	return nil
}

func (m *Module) Stop(context.Context) error {
	if m.stop != nil {
		m.stop()
	}
	m.wg.Wait()
	return nil
}

// ---------------------------------------------------------------- store

func (m *Module) loadCluster(ctx context.Context) (ClusterDoc, uint64, error) {
	var d ClusterDoc
	e, err := m.st.Get(ctx, store.KeyFirewallCluster())
	if api.IsCode(err, api.CodeNotFound) {
		return d, store.MustNotExist, nil
	}
	if err != nil {
		return d, 0, err
	}
	if err := json.Unmarshal(e.Value, &d); err != nil {
		return d, 0, err
	}
	return d, e.Revision, nil
}

func (m *Module) loadLevel(ctx context.Context, key string) (LevelDoc, uint64, error) {
	var d LevelDoc
	e, err := m.st.Get(ctx, key)
	if api.IsCode(err, api.CodeNotFound) {
		return d, store.MustNotExist, nil
	}
	if err != nil {
		return d, 0, err
	}
	if err := json.Unmarshal(e.Value, &d); err != nil {
		return d, 0, err
	}
	return d, e.Revision, nil
}

// guestNICs maps local guests to their host-side NIC names. Convention
// (shared with WP-vm/WP-ct): VM NIC netN is "tap<vmid>i<N>", CT NIC netN
// is "veth<vmid>i<N>".
func (m *Module) guestNICs(ctx context.Context) (map[int][]GuestNIC, error) {
	if m.opts.GuestNICs != nil {
		return m.opts.GuestNICs(ctx)
	}
	out := map[int][]GuestNIC{}
	for _, kind := range []struct{ prefix, ifp string }{{"/guests/qemu/", "tap"}, {"/guests/lxc/", "veth"}} {
		ents, err := m.st.List(ctx, kind.prefix)
		if err != nil {
			return nil, err
		}
		for _, e := range ents {
			if !strings.HasSuffix(e.Key, "/config") {
				continue
			}
			var g struct {
				VMID int    `json:"vmid"`
				Node string `json:"node"`
				Nets map[string]struct {
					Firewall bool `json:"firewall"`
				} `json:"nets"`
			}
			if json.Unmarshal(e.Value, &g) != nil || (g.Node != "" && g.Node != m.node) || g.VMID == 0 {
				continue
			}
			for _, slot := range sortedKeys(g.Nets) {
				var idx int
				if _, err := fmt.Sscanf(slot, "net%d", &idx); err != nil {
					continue
				}
				out[g.VMID] = append(out[g.VMID], GuestNIC{Slot: slot, Iface: fmt.Sprintf("%s%di%d", kind.ifp, g.VMID, idx), Firewall: g.Nets[slot].Firewall})
			}
		}
	}
	return out, nil
}

// guestBridges lists bridges whose guests need DHCP/DNS from the host.
func (m *Module) guestBridges(ctx context.Context) []string {
	set := map[string]bool{"virbr*": true}
	ents, err := m.st.List(ctx, store.PrefixNetwork+m.node+"/")
	if err == nil {
		for _, e := range ents {
			var c api.NetworkConfig
			if json.Unmarshal(e.Value, &c) != nil {
				continue
			}
			switch {
			case c.Type == api.NetBridge && c.ID != "":
				set[c.ID] = true
			case c.Type == api.NetLibvirt && c.Libvirt != nil && c.Libvirt.Bridge != "":
				if !strings.HasPrefix(c.Libvirt.Bridge, "virbr") {
					set[c.Libvirt.Bridge] = true
				}
			}
		}
	}
	return sortedKeys(set)
}

// input assembles the compiler input; mutate (optional) edits the docs
// before compiling (used to validate a change before storing it).
func (m *Module) input(ctx context.Context) (Input, error) {
	cl, _, err := m.loadCluster(ctx)
	if err != nil {
		return Input{}, err
	}
	nd, _, err := m.loadLevel(ctx, store.KeyFirewallNode(m.node))
	if err != nil {
		return Input{}, err
	}
	nics, err := m.guestNICs(ctx)
	if err != nil {
		return Input{}, err
	}
	in := Input{Table: m.table, ManagementCIDRs: m.mgmtCIDRs(), GuestBridges: m.guestBridges(ctx), Cluster: cl, Node: nd}
	ents, err := m.st.List(ctx, "/firewall/guests/")
	if err != nil {
		return Input{}, err
	}
	for _, e := range ents {
		var vmid int
		if _, err := fmt.Sscanf(strings.TrimPrefix(e.Key, "/firewall/guests/"), "%d", &vmid); err != nil {
			continue
		}
		g, ok := nics[vmid]
		if !ok {
			continue // not a guest of this node
		}
		var d LevelDoc
		if json.Unmarshal(e.Value, &d) != nil {
			continue
		}
		in.Guests = append(in.Guests, GuestInput{VMID: vmid, Doc: d, NICs: g})
	}
	return in, nil
}

// enabled reports whether the firewall should be loaded.
func (m *Module) enabled(ctx context.Context) (bool, error) {
	if !m.cfgEnabled() {
		return false, nil
	}
	cl, _, err := m.loadCluster(ctx)
	if err != nil {
		return false, err
	}
	return cl.Options.Enable, nil
}

// tablesPresent reports whether the archmox tables exist.
func (m *Module) tablesPresent(ctx context.Context) bool {
	out, err := m.run.Run(ctx, nil, "nft", "list", "tables")
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.Fields(l)
		if len(f) == 3 && f[0] == "table" && f[2] == m.table && (f[1] == "inet" || f[1] == "bridge") {
			return true
		}
	}
	return false
}

// Reload compiles and loads the ruleset, or removes the archmox tables when
// the firewall is disabled.
func (m *Module) Reload(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloadLocked(ctx)
}

func (m *Module) reloadLocked(ctx context.Context) error {
	on, err := m.enabled(ctx)
	if err != nil {
		return err
	}
	if !on {
		if m.loaded || m.tablesPresent(ctx) {
			script, _ := DeleteScript(m.table)
			if _, err := m.run.Run(ctx, []byte(script), "nft", "-f", "-"); err != nil {
				return err
			}
			m.log.Info("firewall: archmox tables removed (disabled)")
		}
		m.loaded = false
		return nil
	}
	in, err := m.input(ctx)
	if err != nil {
		return err
	}
	script, err := Compile(in)
	if err != nil {
		return err
	}
	if _, err := m.run.Run(ctx, []byte(script), "nft", "-f", "-"); err != nil {
		return err
	}
	m.loaded = true
	return nil
}

// check validates a prospective input: compile, and when the firewall is
// enabled also `nft -c` (dry run in the kernel parser).
func (m *Module) check(ctx context.Context, in Input) error {
	script, err := Compile(in)
	if err != nil {
		return err
	}
	if on, _ := m.enabled(ctx); on {
		if _, err := m.run.Run(ctx, []byte(script), "nft", "-c", "-f", "-"); err != nil {
			return api.BadRequest("nft rejected the ruleset: %v", err)
		}
	}
	return nil
}

// mutateCluster edits the cluster document, validates the whole ruleset,
// stores it and reloads.
func (m *Module) mutateCluster(ctx context.Context, digestIn string, fn func(d *ClusterDoc) error) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, rev, err := m.loadCluster(ctx)
	if err != nil {
		return "", err
	}
	if digestIn != "" && digestIn != fmt.Sprintf("%x", rev) {
		return "", api.Conflict("digest mismatch (modified concurrently)")
	}
	if err := fn(&d); err != nil {
		return "", err
	}
	in, err := m.input(ctx)
	if err != nil {
		return "", err
	}
	in.Cluster = d
	if err := m.check(ctx, in); err != nil {
		return "", err
	}
	b, _ := json.Marshal(d)
	nrev, err := m.st.Put(ctx, store.KeyFirewallCluster(), b, rev)
	if err != nil {
		return "", err
	}
	if err := m.reloadLocked(ctx); err != nil {
		m.log.Error("firewall: reload after change failed", "err", err)
		return "", err
	}
	return fmt.Sprintf("%x", nrev), nil
}

// mutateLevel edits a node or guest document.
func (m *Module) mutateLevel(ctx context.Context, key string, guest int, digestIn string, fn func(d *LevelDoc) error) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, rev, err := m.loadLevel(ctx, key)
	if err != nil {
		return "", err
	}
	if digestIn != "" && digestIn != fmt.Sprintf("%x", rev) {
		return "", api.Conflict("digest mismatch (modified concurrently)")
	}
	if err := fn(&d); err != nil {
		return "", err
	}
	in, err := m.input(ctx)
	if err != nil {
		return "", err
	}
	if guest == 0 {
		in.Node = d
	} else {
		// validate guest rules even if the guest has no NICs here
		found := false
		for i := range in.Guests {
			if in.Guests[i].VMID == guest {
				in.Guests[i].Doc = d
				found = true
			}
		}
		if !found {
			in.Guests = append(in.Guests, GuestInput{VMID: guest, Doc: d})
		}
	}
	if err := m.check(ctx, in); err != nil {
		return "", err
	}
	b, _ := json.Marshal(d)
	nrev, err := m.st.Put(ctx, key, b, rev)
	if err != nil {
		return "", err
	}
	if err := m.reloadLocked(ctx); err != nil {
		m.log.Error("firewall: reload after change failed", "err", err)
		return "", err
	}
	return fmt.Sprintf("%x", nrev), nil
}

// referenced reports whether a group or IP set name is used by any rule.
func (m *Module) referenced(ctx context.Context, d ClusterDoc, group, ipset string) (string, error) {
	uses := func(where string, rules []api.FirewallRule) string {
		for i, r := range rules {
			if group != "" && r.Type == "group" && r.Action == group {
				return fmt.Sprintf("%s rule %d", where, i)
			}
			if ipset != "" && (r.Source == "+"+ipset || r.Dest == "+"+ipset) {
				return fmt.Sprintf("%s rule %d", where, i)
			}
		}
		return ""
	}
	if s := uses("cluster", d.Rules); s != "" {
		return s, nil
	}
	for _, g := range sortedKeys(d.Groups) {
		if s := uses("group "+g, d.Groups[g].Rules); s != "" {
			return s, nil
		}
	}
	ents, err := m.st.List(ctx, store.PrefixFirewall)
	if err != nil {
		return "", err
	}
	for _, e := range ents {
		if e.Key == store.KeyFirewallCluster() {
			continue
		}
		var l LevelDoc
		if json.Unmarshal(e.Value, &l) == nil {
			if s := uses(e.Key, l.Rules); s != "" {
				return s, nil
			}
		}
	}
	return "", nil
}

// Ruleset returns the compiled script for display.
func (m *Module) Ruleset(ctx context.Context) (api.FirewallRuleset, error) {
	on, err := m.enabled(ctx)
	if err != nil {
		return api.FirewallRuleset{}, err
	}
	in, err := m.input(ctx)
	if err != nil {
		return api.FirewallRuleset{}, err
	}
	script, err := Compile(in)
	if err != nil {
		return api.FirewallRuleset{}, err
	}
	return api.FirewallRuleset{Enabled: on, Loaded: m.tablesPresent(ctx), Script: script}, nil
}

// onlyJournalMarkers reports whether journalctl printed nothing but its
// "-- ... --" marker lines.
func onlyJournalMarkers(out []byte) bool {
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "-- ") {
			return false
		}
	}
	return true
}

// Log returns the most recent firewall log lines from the kernel journal.
func (m *Module) Log(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 || limit > 10000 {
		limit = 500
	}
	out, err := m.run.Run(ctx, nil, "journalctl", "-k", "-o", "short-iso", "--no-pager", "-n", fmt.Sprint(limit), "--grep", LogPrefix)
	if err != nil {
		// journalctl --grep exits 1 when nothing matches, printing only
		// "-- No entries --" (or nothing at all).
		if strings.Contains(err.Error(), "exit status 1") && onlyJournalMarkers(out) {
			return []string{}, nil
		}
		return nil, err
	}
	lines := []string{}
	for _, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if l != "" && !strings.HasPrefix(l, "-- ") {
			lines = append(lines, l)
		}
	}
	return lines, nil
}
