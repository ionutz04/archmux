// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tailscale"
	"archmox.dev/archmox/internal/version"
)

// helloResponse is GET /peer/v1/hello (OpenAPI PeerHello).
type helloResponse struct {
	NodeID      string     `json:"node_id"`
	Node        string     `json:"node"`
	Version     string     `json:"version"`
	Protocol    string     `json:"protocol"`
	ClusterID   string     `json:"cluster_id"`
	ClusterName string     `json:"cluster_name"`
	MemberCount int        `json:"member_count"`
	Fresh       bool       `json:"fresh"`
	Guests      []api.VMID `json:"guests"`
	Fingerprint string     `json:"fingerprint"`
}

// pendingEntry is one discovered candidate, kept in memory on every node
// that runs discovery (the leader's list is the one the API shows).
type pendingEntry struct {
	api.PendingNode
	addr  string // ip:port of the candidate's cluster port
	hello helloResponse
}

type discovery struct {
	mu      sync.Mutex
	pending map[string]*pendingEntry // by candidate node id
	running sync.Mutex               // one round at a time
}

func newDiscovery() *discovery { return &discovery{pending: map[string]*pendingEntry{}} }

func (d *discovery) get(id string) (*pendingEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.pending[id]
	if !ok {
		return nil, false
	}
	cp := *e
	return &cp, true
}

func (d *discovery) setState(id string, st api.PendingState, reason string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.pending[id]
	if !ok {
		return false
	}
	e.State, e.Reason = st, reason
	return true
}

func (d *discovery) remove(id string) {
	d.mu.Lock()
	delete(d.pending, id)
	d.mu.Unlock()
}

func (d *discovery) list(includeRejected bool) []api.PendingNode {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]api.PendingNode, 0, len(d.pending))
	for _, e := range d.pending {
		if e.State == api.PendingRejected && !includeRejected {
			continue
		}
		out = append(out, e.PendingNode)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// hello answers GET /peer/v1/hello with this node's identity and state.
func (n *Node) hello() helloResponse {
	ci := n.info()
	h := helloResponse{
		NodeID: n.id.ID, Node: n.id.Name, Version: n.opts.Version, Protocol: version.ProtocolVersion,
		ClusterID: ci.ClusterID, ClusterName: ci.Name, MemberCount: len(n.memberDocs()),
		Guests: n.localGuestIDs(), Fresh: n.isFresh(),
	}
	if m := n.pki.material(); m != nil {
		h.Fingerprint = m.fingerprint
	}
	if h.Guests == nil {
		h.Guests = []api.VMID{}
	}
	return h
}

// localGuestIDs lists the VMIDs in the index (all nodes' guests; on a
// candidate that is a single node they are all local).
func (n *Node) localGuestIDs() []api.VMID {
	var ids []api.VMID
	for _, e := range n.guestIndex() {
		ids = append(ids, e.VMID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func (n *Node) guestIndex() []api.GuestIndexEntry {
	var out []api.GuestIndexEntry
	for _, e := range n.currentFSM().list("/cluster/vmids/") {
		var g api.GuestIndexEntry
		if json.Unmarshal(e.Value, &g) == nil && g.VMID != 0 {
			out = append(out, g)
		}
	}
	return out
}

// isFresh: no guests, no other members and no resources beyond the seeded
// defaults and the config file's resources section (§7.5).
func (n *Node) isFresh() bool {
	f := n.currentFSM()
	if len(n.memberDocs()) > 1 || len(f.list("/cluster/vmids/")) > 0 || len(f.list(store.PrefixGuests)) > 0 ||
		len(f.list(store.PrefixNetwork)) > 0 || len(f.list(store.PrefixBackup)) > 0 {
		return false
	}
	allowed := map[string]bool{"local": true}
	if n.cfg.Resources != nil {
		for _, s := range n.cfg.Resources.Storages {
			allowed[s.ID] = true
		}
	}
	for _, e := range f.list(store.PrefixStorage) {
		if !allowed[strings.TrimPrefix(e.Key, store.PrefixStorage)] {
			return false
		}
	}
	return true
}

// tagged reports whether the tailnet peer behind addr carries a discovery tag.
func (n *Node) tagged(ctx context.Context, addr string) (*tailscale.WhoIs, bool) {
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	w, err := n.ts.WhoIs(tctx, addr)
	if err != nil || w == nil || w.Node == nil {
		return nil, false
	}
	return w, tailscale.HasAnyTag(w.Node.Tags, n.cfg.Cluster.Discovery.Tags)
}

// probeHello fetches a candidate's hello, pinning nothing: the returned
// fingerprint is what later steps pin.
func (n *Node) probeHello(ctx context.Context, addr string) (helloResponse, error) {
	hc := n.tr.pinnedClient("", nil, 5*time.Second)
	var h helloResponse
	if err := n.peerJSON(ctx, hc, http.MethodGet, addr, "/peer/v1/hello", nil, &h); err != nil {
		return h, err
	}
	if h.NodeID == "" || h.Fingerprint == "" {
		return h, fmt.Errorf("incomplete hello from %s", addr)
	}
	return h, nil
}

func (n *Node) runDiscovery(ctx context.Context) {
	if _, err := n.discover(ctx); err != nil {
		n.log.Debug("discovery", "err", err)
	}
}

// discover runs one discovery round (§7.4) and returns the pending list.
func (n *Node) discover(ctx context.Context) ([]api.PendingNode, error) {
	n.disc.running.Lock()
	defer n.disc.running.Unlock()
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, err := n.ts.Status(tctx)
	if err != nil {
		return n.disc.list(true), api.Unavailable("tailscale status: %v", err)
	}
	if st == nil || st.BackendState != "Running" {
		return n.disc.list(true), nil
	}
	members := n.memberDocs()
	memberIP := map[string]bool{}
	memberID := map[string]bool{}
	memberName := map[string]bool{}
	for _, m := range members {
		memberIP[m.TailscaleIP] = true
		memberID[m.ID] = true
		memberName[m.Name] = true
	}
	seen := map[string]bool{}
	now := n.nowUTC()
	for _, p := range st.Peer {
		if !p.Online || !tailscale.HasAnyTag(p.Tags, n.cfg.Cluster.Discovery.Tags) {
			continue
		}
		ip := firstIPv4(p.TailscaleIPs)
		if ip == "" || memberIP[ip] {
			continue
		}
		addr := net.JoinHostPort(ip, fmt.Sprint(n.cfg.Listen.ClusterPort))
		h, err := n.probeHello(ctx, addr)
		if err != nil {
			n.log.Debug("discovery: hello failed", "peer", p.HostName, "addr", addr, "err", err)
			continue
		}
		if h.NodeID == n.id.ID || memberID[h.NodeID] {
			continue
		}
		if _, ok := n.tagged(ctx, addr); !ok {
			n.log.Debug("discovery: whois has no cluster tag", "peer", p.HostName, "addr", addr)
			continue
		}
		seen[h.NodeID] = true
		n.disc.mu.Lock()
		e, ok := n.disc.pending[h.NodeID]
		if !ok {
			e = &pendingEntry{PendingNode: api.PendingNode{ID: h.NodeID, FirstSeen: now}}
			n.disc.pending[h.NodeID] = e
		}
		prev := e.State
		e.addr, e.hello = addr, h
		e.Name, e.TailscaleIP, e.DNSName = h.Node, ip, strings.TrimSuffix(p.DNSName, ".")
		e.Tags, e.Version, e.Fingerprint = append([]string(nil), p.Tags...), h.Version, h.Fingerprint
		e.Guests, e.LastSeen = len(h.Guests), now
		e.Conflicts = nil
		switch e.State {
		case api.PendingJoining, api.PendingAwaitConsent:
			// in progress; keep
		default:
			e.State, e.Reason = api.PendingDiscovered, ""
			if _, rej := n.currentFSM().get(store.KeyClusterRejected(h.NodeID)); rej == nil {
				e.State, e.Reason = api.PendingRejected, "rejected by an administrator"
			} else if reason, conflicts := n.compatibility(h, memberName); reason != "" {
				e.State, e.Reason, e.Conflicts = api.PendingIncompatible, reason, conflicts
			}
		}
		changed := prev != e.State || !ok
		cp := e.PendingNode
		n.disc.mu.Unlock()
		if changed {
			n.publish("cluster.pending", cp.ID, cp)
		}
	}
	// Forget candidates that are gone (offline, untagged, joined elsewhere).
	n.disc.mu.Lock()
	for id, e := range n.disc.pending {
		if !seen[id] && e.State != api.PendingJoining {
			delete(n.disc.pending, id)
		}
	}
	n.disc.mu.Unlock()
	if n.isLeader() {
		n.autoAccept(ctx)
	}
	return n.disc.list(true), nil
}

// compatibility returns why a candidate cannot join ("" if it can).
func (n *Node) compatibility(h helloResponse, memberName map[string]bool) (string, []api.VMID) {
	if major(h.Protocol) != major(version.ProtocolVersion) {
		return fmt.Sprintf("protocol %s is incompatible with %s", h.Protocol, version.ProtocolVersion), nil
	}
	if !api.NodeNameRe.MatchString(h.Node) {
		return fmt.Sprintf("invalid node name %q", h.Node), nil
	}
	if memberName[h.Node] {
		return fmt.Sprintf("a member named %s already exists", h.Node), nil
	}
	var conflicts []api.VMID
	for _, g := range n.guestIndex() {
		for _, v := range h.Guests {
			if g.VMID == v {
				conflicts = append(conflicts, v)
			}
		}
	}
	if len(conflicts) > 0 {
		return fmt.Sprintf("%d VMID(s) already in use", len(conflicts)), conflicts
	}
	return "", nil
}

func major(v string) string {
	if i := strings.IndexByte(v, '.'); i > 0 {
		return v[:i]
	}
	return v
}

func firstIPv4(ips []string) string {
	for _, s := range ips {
		if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
			return ip.String()
		}
	}
	return ""
}

// autoAccept starts joins for pending candidates matched by cluster.auto_accept.
func (n *Node) autoAccept(ctx context.Context) {
	policy := strings.TrimSpace(n.cfg.Cluster.AutoAccept)
	if policy == "" || policy == "none" {
		return
	}
	var tags []string
	if policy != "all" {
		for _, t := range strings.Split(policy, ",") {
			tags = append(tags, strings.TrimSpace(t))
		}
	}
	for _, p := range n.disc.list(false) {
		if p.State != api.PendingDiscovered {
			continue
		}
		if policy != "all" && !tailscale.HasAnyTag(p.Tags, tags) {
			continue
		}
		if _, err := n.acceptLocal(ctx, p.ID, "root@pam", "auto"); err != nil {
			n.log.Warn("auto-accept", "node", p.Name, "err", err)
		}
	}
}

func (n *Node) publish(typ, id string, data any) {
	if n.events == nil {
		return
	}
	n.events.Publish(api.Event{Type: typ, Node: n.id.Name, ID: id, Time: n.nowUTC(), Data: mustJSON(data)})
}

// ---------------------------------------------------------------- Service: pending

// Pending lists discovered candidates (answered by the leader).
func (n *Node) Pending(ctx context.Context, includeRejected bool) ([]api.PendingNode, error) {
	if !n.isLeader() {
		var out []api.PendingNode
		err := n.leaderCall(ctx, "pending", leaderArgs{All: includeRejected}, &out)
		return out, err
	}
	return n.disc.list(includeRejected), nil
}

// Scan runs one discovery round now (POST /cluster/discovery/scan).
func (n *Node) Scan(ctx context.Context) ([]api.PendingNode, error) {
	if !n.isLeader() {
		var out []api.PendingNode
		err := n.leaderCall(ctx, "scan", leaderArgs{}, &out)
		return out, err
	}
	list, err := n.discover(ctx)
	if err != nil {
		return nil, err
	}
	return filterRejected(list), nil
}

func filterRejected(in []api.PendingNode) []api.PendingNode {
	out := in[:0]
	for _, p := range in {
		if p.State != api.PendingRejected {
			out = append(out, p)
		}
	}
	return out
}

// Reject persists a rejection (/cluster/rejected/<id>); the node stays
// hidden from the pending list until Unreject.
func (n *Node) Reject(ctx context.Context, id string) error {
	if !n.isLeader() {
		return n.leaderCall(ctx, "reject", leaderArgs{ID: id}, nil)
	}
	e, ok := n.disc.get(id)
	if !ok {
		return api.NotFound("pending node %s not found", id)
	}
	if e.State == api.PendingJoining {
		return api.Conflict("node %s is joining", e.Name)
	}
	doc := map[string]any{"id": id, "node": e.Name, "rejected_at": n.nowUTC()}
	if _, err := n.store.Put(ctx, store.KeyClusterRejected(id), mustJSON(doc), store.AnyRevision); err != nil {
		return err
	}
	n.disc.setState(id, api.PendingRejected, "rejected by an administrator")
	if e, ok := n.disc.get(id); ok {
		n.publish("cluster.pending", id, e.PendingNode)
	}
	return nil
}

// Unreject removes a rejection; the node becomes pending again on the
// next discovery round.
func (n *Node) Unreject(ctx context.Context, id string) error {
	if !n.isLeader() {
		return n.leaderCall(ctx, "unreject", leaderArgs{ID: id}, nil)
	}
	if err := n.store.Delete(ctx, store.KeyClusterRejected(id), store.AnyRevision); err != nil && !api.IsCode(err, api.CodeNotFound) {
		return err
	}
	if n.disc.setState(id, api.PendingDiscovered, "") {
		if e, ok := n.disc.get(id); ok {
			n.publish("cluster.pending", id, e.PendingNode)
		}
	}
	return nil
}

// whoisName returns the tailnet node name for logs.
func whoisName(w *tailscale.WhoIs) string {
	if w == nil || w.Node == nil {
		return ""
	}
	return strings.TrimSuffix(w.Node.Name, ".")
}
