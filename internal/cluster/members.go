// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
)

// liveness is the result of the periodic member probes.
type liveness struct {
	mu   sync.Mutex
	seen map[string]time.Time // node id -> last successful probe
	ttl  time.Duration
}

func newLiveness() *liveness { return &liveness{seen: map[string]time.Time{}, ttl: 20 * time.Second} }

func (l *liveness) online(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.seen[id]
	return ok && time.Since(t) < l.ttl
}

func (l *liveness) set(id string, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ok {
		l.seen[id] = time.Now()
	} else {
		delete(l.seen, id)
	}
}

type pingReply struct {
	Node    string `json:"node"`
	ID      string `json:"id"`
	Leader  bool   `json:"leader"`
	Applied uint64 `json:"applied"`
}

// probeOne pings a member over mTLS and records the result.
func (n *Node) probeOne(ctx context.Context, d memberDoc) bool {
	if d.ID == n.id.ID {
		return true
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var reply pingReply
	err := n.peerJSON(pctx, n.memberHTTP, http.MethodGet, d.Addr, "/peer/v1/ping", nil, &reply)
	ok := err == nil && reply.ID == d.ID
	n.live.set(d.ID, ok)
	return ok
}

// probeMembers probes every other member in parallel.
func (n *Node) probeMembers(ctx context.Context) {
	var wg sync.WaitGroup
	for _, d := range n.memberDocs() {
		if d.ID == n.id.ID {
			continue
		}
		wg.Add(1)
		go func(d memberDoc) {
			defer wg.Done()
			n.probeOne(ctx, d)
		}(d)
	}
	wg.Wait()
}

// rebalanceVoters (leader only) keeps the voter set at the largest odd
// number <= max_voters and <= members, preferring the leader and then the
// longest-standing members (§7.5). Only online members are promoted.
func (n *Node) rebalanceVoters(ctx context.Context) {
	r := n.currentRaft()
	if r == nil || r.State() != raft.Leader {
		return
	}
	cf := r.GetConfiguration()
	if cf.Error() != nil {
		return
	}
	servers := cf.Configuration().Servers
	joined := map[string]time.Time{}
	for _, d := range n.memberDocs() {
		joined[d.ID] = d.JoinedAt
	}
	want := n.cfg.Cluster.MaxVoters
	if want > len(servers) {
		want = len(servers)
	}
	if want%2 == 0 {
		want--
	}
	if want < 1 {
		want = 1
	}
	byAge := func(a, b raft.Server) bool {
		if string(a.ID) == n.id.ID {
			return true
		}
		if string(b.ID) == n.id.ID {
			return false
		}
		ja, jb := joined[string(a.ID)], joined[string(b.ID)]
		if !ja.Equal(jb) {
			return ja.Before(jb)
		}
		return a.ID < b.ID
	}
	var voters, nonvoters []raft.Server
	for _, s := range servers {
		if s.Suffrage == raft.Voter {
			voters = append(voters, s)
		} else {
			nonvoters = append(nonvoters, s)
		}
	}
	sort.Slice(voters, func(i, j int) bool { return byAge(voters[i], voters[j]) })
	sort.Slice(nonvoters, func(i, j int) bool { return byAge(nonvoters[i], nonvoters[j]) })
	for len(voters) < want && len(nonvoters) > 0 {
		c := nonvoters[0]
		nonvoters = nonvoters[1:]
		if !n.live.online(string(c.ID)) {
			continue
		}
		if err := r.AddVoter(c.ID, c.Address, 0, 10*time.Second).Error(); err != nil {
			n.log.Warn("promote voter", "id", c.ID, "err", err)
			return
		}
		n.log.Info("promoted to voter", "id", c.ID)
		voters = append(voters, c)
	}
	for len(voters) > want {
		c := voters[len(voters)-1]
		if string(c.ID) == n.id.ID {
			break
		}
		if err := r.DemoteVoter(c.ID, 0, 10*time.Second).Error(); err != nil {
			n.log.Warn("demote voter", "id", c.ID, "err", err)
			return
		}
		n.log.Info("demoted to nonvoter", "id", c.ID)
		voters = voters[:len(voters)-1]
	}
	_ = ctx
}

// Remove removes a member (DELETE /cluster/nodes/{node}). Its guests must
// be gone unless force, which marks their index entries orphaned.
func (n *Node) Remove(ctx context.Context, node string, force bool) error {
	if !n.isLeader() {
		return n.leaderCall(ctx, "remove", leaderArgs{Node: node, Force: force}, nil)
	}
	return n.removeLocal(ctx, node, force)
}

func (n *Node) removeLocal(ctx context.Context, node string, force bool) error {
	d, ok := n.memberByName(node)
	if !ok {
		return api.NotFound("node %s is not a cluster member", node)
	}
	r := n.currentRaft()
	if r == nil {
		return noQuorum("raft is not running")
	}
	if d.ID == n.id.ID {
		// Removing the leader: hand leadership to another voter first and
		// let the new leader do it.
		if err := r.LeadershipTransfer().Error(); err != nil {
			return api.Conflict("cannot remove the only voter %s; run `archmox cluster recover --standalone` on the surviving node instead", node)
		}
		if err := n.waitOtherLeader(ctx, 10*time.Second); err != nil {
			return err
		}
		return n.leaderCall(ctx, "remove", leaderArgs{Node: node, Force: force}, nil)
	}
	var ops []store.Op
	var remaining []api.VMID
	for _, e := range n.currentFSM().list("/cluster/vmids/") {
		var g api.GuestIndexEntry
		if json.Unmarshal(e.Value, &g) != nil || g.Node != node {
			continue
		}
		remaining = append(remaining, g.VMID)
		if force {
			g.Orphaned = true
			ops = append(ops, store.Op{Key: e.Key, Value: mustJSON(g), ExpectRev: e.Revision})
		}
	}
	if len(remaining) > 0 && !force {
		return api.Conflict("node %s still has %d guest(s) (%s); migrate or delete them, or use force", node, len(remaining), vmidList(remaining))
	}
	f := n.currentFSM()
	ops = append(ops, store.Op{Key: store.KeyClusterNode(node), Value: nil, ExpectRev: store.AnyRevision})
	for _, e := range f.list(store.PrefixNetwork + node + "/") {
		ops = append(ops, store.Op{Key: e.Key, Value: nil, ExpectRev: store.AnyRevision})
	}
	if _, err := f.get(store.KeyFirewallNode(node)); err == nil {
		ops = append(ops, store.Op{Key: store.KeyFirewallNode(node), Value: nil, ExpectRev: store.AnyRevision})
	}
	if _, err := n.store.Txn(ctx, ops); err != nil {
		return err
	}
	if err := r.RemoveServer(raft.ServerID(d.ID), 0, 10*time.Second).Error(); err != nil {
		return noQuorum("raft remove server: %v", err)
	}
	n.live.set(d.ID, false)
	n.rebalanceVoters(ctx)
	n.publish("cluster.member", node, map[string]any{"node": node, "id": d.ID, "action": "removed"})
	n.log.Info("member removed", "node", node, "id", d.ID)
	return nil
}

func vmidList(ids []api.VMID) string {
	s := make([]string, len(ids))
	for i, v := range ids {
		s[i] = fmt.Sprint(int(v))
	}
	return strings.Join(s, ",")
}

func (n *Node) waitOtherLeader(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if id := n.leaderID(); id != "" && id != n.id.ID {
			return nil
		}
		if time.Now().After(deadline) {
			return noQuorum("leadership transfer did not complete")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// RecoverStandalone forces this node into a single-voter cluster with its
// last applied state (`archmox cluster recover --standalone`, §7.7). The
// other members are dropped from the membership records; their guests'
// index entries are marked orphaned.
func (n *Node) RecoverStandalone(ctx context.Context) error {
	n.joinMu.Lock()
	defer n.joinMu.Unlock()
	n.closeRaft()
	logs, snaps, rt, err := n.openStores()
	if err != nil {
		return err
	}
	rc := raft.Configuration{Servers: []raft.Server{{Suffrage: raft.Voter, ID: raft.ServerID(n.id.ID), Address: raft.ServerAddress(n.addr)}}}
	if err := raft.RecoverCluster(n.raftConfig(), newFSM(), logs, logs, snaps, rt, rc); err != nil {
		logs.Close()
		return fmt.Errorf("raft recover: %w", err)
	}
	logs.Close()
	if err := n.openRaft(ctx, false); err != nil {
		return err
	}
	if err := n.waitLeader(ctx, 30*time.Second); err != nil {
		return err
	}
	var ops []store.Op
	for _, d := range n.memberDocs() {
		if d.ID == n.id.ID {
			continue
		}
		ops = append(ops, store.Op{Key: store.KeyClusterNode(d.Name), Value: nil, ExpectRev: store.AnyRevision})
		n.live.set(d.ID, false)
	}
	for _, e := range n.currentFSM().list("/cluster/vmids/") {
		var g api.GuestIndexEntry
		if json.Unmarshal(e.Value, &g) == nil && g.Node != n.id.Name && !g.Orphaned {
			g.Orphaned = true
			ops = append(ops, store.Op{Key: e.Key, Value: mustJSON(g), ExpectRev: e.Revision})
		}
	}
	if len(ops) > 0 {
		if _, err := n.store.Txn(ctx, ops); err != nil {
			return err
		}
	}
	n.reconcileSelf(ctx)
	n.publish("cluster.member", n.id.Name, map[string]any{"node": n.id.Name, "id": n.id.ID, "action": "recovered"})
	n.log.Warn("cluster recovered as standalone", "node", n.id.Name)
	return nil
}
