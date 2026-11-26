// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/store"
)

// TestSingleNode: bootstrap, status "single", persistence across a
// restart, and address recovery when the cluster port changes.
func TestSingleNode(t *testing.T) {
	tc := newTestCluster(t)
	n := tc.add(1)
	ctx := context.Background()

	var st api.ClusterStatus
	if code := n.apiJSON("GET", "/cluster/status", nil, &st); code != 200 {
		t.Fatalf("status: %d", code)
	}
	if st.Mode != "single" || !st.Quorate || st.Leader != "n1" || len(st.Nodes) != 1 || st.Nodes[0].Role != api.RoleVoter || !st.Nodes[0].Leader || st.ClusterID == "" {
		t.Fatalf("status: %+v", st)
	}
	if p := st.Policy; p == nil || p.AutoAccept != n.cfg.Cluster.AutoAccept || p.AcceptInvitations != n.cfg.Cluster.Join.AcceptInvitations ||
		p.MaxVoters != n.cfg.Cluster.MaxVoters || p.DiscoveryInterval != "200ms" || len(p.DiscoveryTags) != len(n.cfg.Cluster.Discovery.Tags) {
		t.Fatalf("policy: %+v", st.Policy)
	}
	if _, err := n.node.Store().Get(ctx, store.KeyCACert); err != nil {
		t.Fatalf("CA not seeded: %v", err)
	}
	if _, err := n.node.Store().Put(ctx, "/storage/local", []byte(`{"storage":"local"}`), store.MustNotExist); err != nil {
		t.Fatal(err)
	}
	vmid, err := n.node.AllocVMID(ctx, 0, api.GuestQEMU, "vm", "")
	if err != nil || vmid != 100 {
		t.Fatalf("alloc: %d %v", vmid, err)
	}
	if _, err := n.node.AllocVMID(ctx, 100, api.GuestLXC, "ct", ""); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("alloc taken: %v", err)
	}
	var next map[string]int
	if code := n.apiJSON("GET", "/cluster/nextid", nil, &next); code != 200 || next["vmid"] != 101 {
		t.Fatalf("nextid: %d %v", code, next)
	}
	if code, _ := n.api("GET", "/cluster/nextid?vmid=100", nil); code != 409 {
		t.Fatalf("nextid taken: %d", code)
	}
	id, clusterID := n.node.LocalID(), st.ClusterID

	// Restart on the same port: same identity, data kept.
	n.restart()
	if n.node.LocalID() != id {
		t.Fatalf("node id changed across restart")
	}
	if e, err := n.node.Store().Get(ctx, "/storage/local"); err != nil || string(e.Value) != `{"storage":"local"}` {
		t.Fatalf("data lost across restart: %v", err)
	}
	if n.node.info().ClusterID != clusterID {
		t.Fatalf("cluster id changed")
	}
	// Restart on a different port: single-voter address recovery.
	n.close()
	n.cfg.Listen.ClusterPort = freePort(t)
	n.start()
	if err := n.node.waitLeader(ctx, 10*time.Second); err != nil {
		t.Fatalf("no leader after address change: %v", err)
	}
	if _, err := n.node.Store().Put(ctx, "/storage/after", []byte(`{}`), store.MustNotExist); err != nil {
		t.Fatalf("write after address change: %v", err)
	}
	waitFor(t, "self record updated", 5*time.Second, func() bool {
		d, ok := n.node.memberByName("n1")
		return ok && d.Addr == n.node.addr
	})
}

// TestJoinFreshAuto: a fresh tagged node is discovered, auto-accepted and
// joins as a nonvoter (two nodes = one voter). Writes on the follower are
// forwarded to the leader; losing the nonvoter keeps writes working.
func TestJoinFreshAuto(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1, withAutoAccept("all"))
	n2 := tc.add(2)
	ctx := context.Background()
	clusterID := n1.node.info().ClusterID

	tc.waitMembers(n1, 2)
	tc.waitMembers(n2, 2)
	waitFor(t, "n2 to follow n1's cluster", 10*time.Second, func() bool { return n2.node.info().ClusterID == clusterID })
	waitFor(t, "roles", 10*time.Second, func() bool {
		r := roles(n1)
		return r["n1"] == api.RoleVoter && r["n2"] == api.RoleNonvoter
	})
	var st api.ClusterStatus
	n2.apiJSON("GET", "/cluster/status", nil, &st)
	if st.Mode != "cluster" || st.Leader != "n1" || !st.Quorate {
		t.Fatalf("status on n2: %+v", st)
	}
	waitFor(t, "n2 online on n1", 5*time.Second, func() bool {
		for _, m := range st.Nodes {
			if m.Name == "n2" && m.Online {
				return true
			}
		}
		n1.apiJSON("GET", "/cluster/status", nil, &st)
		return false
	})
	// write on the follower, read on the leader
	rev, err := n2.node.Store().Put(ctx, "/storage/from-n2", []byte(`{"x":1}`), store.MustNotExist)
	if err != nil {
		t.Fatalf("forwarded write: %v", err)
	}
	if err := n2.node.Store().ReadBarrier(ctx); err != nil {
		t.Fatalf("follower read barrier: %v", err)
	}
	e, err := n1.node.Store().Get(ctx, "/storage/from-n2")
	if err != nil || e.Revision != rev {
		t.Fatalf("leader does not have the forwarded write: %+v %v", e, err)
	}
	// pending list becomes empty on both once the join task ends (n2
	// forwards the query to the leader)
	waitFor(t, "empty pending list", 15*time.Second, func() bool {
		var pending []api.PendingNode
		code := n2.apiJSON("GET", "/cluster/pending", nil, &pending)
		return code == 200 && len(pending) == 0
	})
	// losing the nonvoter changes nothing
	n2.close()
	if _, err := n1.node.Store().Put(ctx, "/storage/after-loss", []byte(`{}`), store.MustNotExist); err != nil {
		t.Fatalf("write after losing the nonvoter: %v", err)
	}
	waitFor(t, "n2 offline", 5*time.Second, func() bool {
		members, _ := n1.node.Members(ctx)
		for _, m := range members {
			if m.Name == "n2" {
				return !m.Online
			}
		}
		return false
	})
	// n2 comes back and catches up
	n2.start()
	waitFor(t, "n2 caught up", 10*time.Second, func() bool {
		_, err := n2.node.Store().Get(ctx, "/storage/after-loss")
		return err == nil
	})
}

// TestJoinConsent: accept_invitations "never" makes the candidate ask for
// local approval; accepting the invitation on the candidate completes the join.
func TestJoinConsent(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2, withAcceptInvitations("never"))

	var pending []api.PendingNode
	waitFor(t, "n2 pending", 10*time.Second, func() bool {
		pending = nil
		n1.apiJSON("POST", "/cluster/discovery/scan", nil, &pending)
		return len(pending) == 1 && pending[0].State == api.PendingDiscovered
	})
	var ref api.TaskRef
	if code := n1.apiJSON("POST", "/cluster/pending/"+pending[0].ID+"/accept", map[string]string{"role": "auto"}, &ref); code != 202 {
		t.Fatalf("accept: %d", code)
	}
	waitFor(t, "await_consent", 10*time.Second, func() bool {
		pending = nil
		n1.apiJSON("GET", "/cluster/pending", nil, &pending)
		return len(pending) == 1 && pending[0].State == api.PendingAwaitConsent
	})
	var inv []api.Invitation
	waitFor(t, "invitation on n2", 5*time.Second, func() bool {
		inv = nil
		n2.apiJSON("GET", "/cluster/invitations", nil, &inv)
		return len(inv) == 1
	})
	if inv[0].ClusterID != n1.node.info().ClusterID || inv[0].FromIP != "127.0.0.1" || !strings.HasPrefix(inv[0].FromNode, "n1") {
		t.Fatalf("invitation: %+v", inv[0])
	}
	var ref2 api.TaskRef
	if code := n2.apiJSON("POST", "/cluster/invitations/"+inv[0].ID+"/accept", nil, &ref2); code != 202 {
		t.Fatalf("invitation accept: %d", code)
	}
	n2.waitTask(ref2.UPID)
	n1.waitTask(ref.UPID)
	tc.waitMembers(n2, 2)
	if n2.node.info().ClusterID != n1.node.info().ClusterID {
		t.Fatalf("n2 did not join")
	}
	n2.apiJSON("GET", "/cluster/invitations", nil, &inv)
	if len(inv) != 0 {
		t.Fatalf("invitation not consumed: %+v", inv)
	}
}

// TestJoinDeclined: declining the invitation fails the leader's task.
func TestJoinDeclined(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2, withAcceptInvitations("never"))
	var pending []api.PendingNode
	waitFor(t, "n2 pending", 10*time.Second, func() bool {
		pending = nil
		n1.apiJSON("POST", "/cluster/discovery/scan", nil, &pending)
		return len(pending) == 1
	})
	var ref api.TaskRef
	n1.apiJSON("POST", "/cluster/pending/"+pending[0].ID+"/accept", nil, &ref)
	var inv []api.Invitation
	waitFor(t, "invitation", 5*time.Second, func() bool {
		inv = nil
		n2.apiJSON("GET", "/cluster/invitations", nil, &inv)
		return len(inv) == 1
	})
	if code, _ := n2.api("POST", "/cluster/invitations/"+inv[0].ID+"/decline", nil); code != 204 {
		t.Fatalf("decline: %d", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	task, err := n1.tm.Wait(ctx, ref.UPID)
	if err != nil || task.Status != api.TaskError || !strings.Contains(task.ExitStatus, "declined") {
		t.Fatalf("leader task: %+v %v", task, err)
	}
	waitFor(t, "pending again", 5*time.Second, func() bool {
		pending = nil
		n1.apiJSON("GET", "/cluster/pending", nil, &pending)
		return len(pending) == 1 && pending[0].State == api.PendingDiscovered
	})
}

// TestVMIDConflict: a candidate whose guest uses a VMID the cluster has is
// incompatible, and accept is refused.
func TestVMIDConflict(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2, withAcceptInvitations("always")) // not fresh: it has guests
	ctx := context.Background()
	if _, err := n1.node.AllocVMID(ctx, 100, api.GuestQEMU, "a", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := n2.node.AllocVMID(ctx, 100, api.GuestLXC, "b", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := n2.node.AllocVMID(ctx, 200, api.GuestLXC, "c", ""); err != nil {
		t.Fatal(err)
	}
	var pending []api.PendingNode
	waitFor(t, "incompatible", 10*time.Second, func() bool {
		pending = nil
		n1.apiJSON("POST", "/cluster/discovery/scan", nil, &pending)
		return len(pending) == 1 && pending[0].State == api.PendingIncompatible
	})
	if len(pending[0].Conflicts) != 1 || pending[0].Conflicts[0] != 100 || pending[0].Guests != 2 {
		t.Fatalf("pending: %+v", pending[0])
	}
	if code, body := n1.api("POST", "/cluster/pending/"+pending[0].ID+"/accept", nil); code != 409 {
		t.Fatalf("accept incompatible: %d %s", code, body)
	}
	// Resolve the conflict on the candidate; the next scan makes it pending,
	// and the join carries its guest index over.
	if err := n2.node.ReleaseVMID(ctx, 100); err != nil {
		t.Fatal(err)
	}
	tc.accept(n1, n2)
	tc.waitMembers(n2, 2)
	e, err := n1.node.Store().Get(ctx, store.KeyVMIDIndex(200))
	if err != nil || !strings.Contains(string(e.Value), `"node":"n2"`) {
		t.Fatalf("guest index of n2 not imported: %v %s", err, e.Value)
	}
}

// TestRejectUnreject: rejection persists in the store and hides the node.
func TestRejectUnreject(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2)
	var pending []api.PendingNode
	waitFor(t, "n2 pending", 10*time.Second, func() bool {
		pending = nil
		n1.apiJSON("POST", "/cluster/discovery/scan", nil, &pending)
		return len(pending) == 1
	})
	id := pending[0].ID
	if code, _ := n1.api("POST", "/cluster/pending/"+id+"/reject", nil); code != 204 {
		t.Fatalf("reject: %d", code)
	}
	n1.apiJSON("POST", "/cluster/discovery/scan", nil, &pending)
	if len(pending) != 0 {
		t.Fatalf("rejected node listed: %+v", pending)
	}
	n1.apiJSON("GET", "/cluster/pending?all=1", nil, &pending)
	if len(pending) != 1 || pending[0].State != api.PendingRejected {
		t.Fatalf("all: %+v", pending)
	}
	if _, err := n1.node.Store().Get(context.Background(), store.KeyClusterRejected(id)); err != nil {
		t.Fatalf("rejection not persisted: %v", err)
	}
	if code, _ := n1.api("POST", "/cluster/pending/"+id+"/accept", nil); code != 409 {
		t.Fatalf("accept rejected: %d", code)
	}
	if code, _ := n1.api("DELETE", "/cluster/pending/"+id+"/reject", nil); code != 204 {
		t.Fatalf("unreject: %d", code)
	}
	waitFor(t, "pending again", 5*time.Second, func() bool {
		pending = nil
		n1.apiJSON("POST", "/cluster/discovery/scan", nil, &pending)
		return len(pending) == 1 && pending[0].State == api.PendingDiscovered
	})
	_ = n2
}

// TestThreeNodes: three members become three voters, the cluster tolerates
// the loss of the leader (failover), and the dead node can be removed.
func TestThreeNodes(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2)
	n3 := tc.add(3)
	ctx := context.Background()
	tc.accept(n1, n2)
	tc.accept(n1, n3)
	tc.waitMembers(n3, 3)
	waitFor(t, "three voters", 15*time.Second, func() bool {
		r := roles(n1)
		return r["n1"] == api.RoleVoter && r["n2"] == api.RoleVoter && r["n3"] == api.RoleVoter
	})
	if _, err := n3.node.Store().Put(ctx, "/storage/s3", []byte(`{}`), store.MustNotExist); err != nil {
		t.Fatal(err)
	}
	// Leader failover.
	n1.close()
	var leader *testNode
	waitFor(t, "new leader", 15*time.Second, func() bool {
		leader = tc.leader()
		return leader != nil && leader != n1
	})
	if _, err := n2.node.Store().Put(ctx, "/storage/after-failover", []byte(`{}`), store.MustNotExist); err != nil {
		t.Fatalf("write after failover: %v", err)
	}
	if err := n3.node.Store().ReadBarrier(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := n3.node.Store().Get(ctx, "/storage/after-failover"); err != nil {
		t.Fatalf("replication after failover: %v", err)
	}
	var st api.ClusterStatus
	n3.apiJSON("GET", "/cluster/status", nil, &st)
	if st.Leader != leader.name || !st.Quorate {
		t.Fatalf("status after failover: %+v", st)
	}
	// Removal of the dead node, requested on a follower (forwarded to the leader).
	follower := n2
	if leader == n2 {
		follower = n3
	}
	if _, err := follower.node.AllocVMID(ctx, 9000, api.GuestQEMU, "ghost", "n1"); err != nil {
		t.Fatal(err)
	}
	var ref api.TaskRef
	follower.apiJSON("DELETE", "/cluster/nodes/n1", nil, &ref)
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	task, _ := follower.tm.Wait(wctx, ref.UPID)
	cancel()
	if task.Status != api.TaskError || !strings.Contains(task.ExitStatus, "9000") {
		t.Fatalf("remove with guests must fail: %+v", task)
	}
	follower.apiJSON("DELETE", "/cluster/nodes/n1?force=1", nil, &ref)
	follower.waitTask(ref.UPID)
	tc.waitMembers(follower, 2)
	e, _ := leader.node.Store().Get(ctx, store.KeyVMIDIndex(9000))
	if !strings.Contains(string(e.Value), `"orphaned":true`) {
		t.Fatalf("index entry not orphaned: %s", e.Value)
	}
	waitFor(t, "voter set shrinks to one", 15*time.Second, func() bool {
		r := roles(leader)
		voters := 0
		for _, role := range r {
			if role == api.RoleVoter {
				voters++
			}
		}
		return len(r) == 2 && voters == 1
	})
	if code, _ := follower.api("DELETE", "/cluster/nodes/n1", nil); code != 404 {
		t.Fatalf("remove unknown: %d", code)
	}
}

// TestFiveNodesVoterCap: with max_voters 3, five members have three voters;
// the leader stays a voter and the two youngest members are nonvoters.
func TestFiveNodesVoterCap(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1, withMaxVoters(3), withAutoAccept("all"))
	for i := 2; i <= 5; i++ {
		tc.add(i)
	}
	tc.waitMembers(n1, 5)
	waitFor(t, "3 voters of 5", 30*time.Second, func() bool {
		r := roles(n1)
		voters := 0
		for _, role := range r {
			if role == api.RoleVoter {
				voters++
			}
		}
		return len(r) == 5 && voters == 3 && r["n1"] == api.RoleVoter
	})
	ctx := context.Background()
	for _, n := range tc.nodes {
		tc.waitMembers(n, 5)
		if err := n.node.waitLeader(ctx, 15*time.Second); err != nil {
			t.Fatalf("%s: %v", n.name, err)
		}
	}
	last := tc.nodes[4]
	if _, err := last.node.Store().Put(ctx, "/storage/five", []byte(`{}`), store.MustNotExist); err != nil {
		t.Fatal(err)
	}
	for _, n := range tc.nodes {
		if err := n.node.Store().ReadBarrier(ctx); err != nil {
			t.Fatalf("%s barrier: %v", n.name, err)
		}
		if _, err := n.node.Store().Get(ctx, "/storage/five"); err != nil {
			t.Fatalf("%s missing replicated key: %v", n.name, err)
		}
	}
}

// TestRecoverStandalone: a nonvoter that lost the only voter is read-only
// until it is recovered as a standalone cluster.
func TestRecoverStandalone(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2)
	ctx := context.Background()
	tc.accept(n1, n2)
	tc.waitMembers(n2, 2)
	if _, err := n1.node.Store().Put(ctx, "/storage/keep", []byte(`{}`), store.MustNotExist); err != nil {
		t.Fatal(err)
	}
	if _, err := n1.node.AllocVMID(ctx, 100, api.GuestQEMU, "on-n1", ""); err != nil {
		t.Fatal(err)
	}
	if err := n2.node.Store().ReadBarrier(ctx); err != nil {
		t.Fatal(err)
	}
	n1.close()
	waitFor(t, "n2 has no leader", 10*time.Second, func() bool { return n2.node.leaderAddr() == "" })
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	_, err := n2.node.Store().Put(wctx, "/storage/nope", []byte(`{}`), store.MustNotExist)
	cancel()
	if !api.IsCode(err, api.CodeNoQuorum) {
		t.Fatalf("write without quorum: want no_quorum, got %v", err)
	}
	if _, err := n2.node.Store().Get(ctx, "/storage/keep"); err != nil {
		t.Fatalf("reads must still work: %v", err)
	}
	var st api.ClusterStatus
	n2.apiJSON("GET", "/cluster/status", nil, &st)
	if st.Quorate {
		t.Fatalf("status must not be quorate: %+v", st)
	}
	if code, body := n2.api("POST", "/cluster/recover", map[string]any{"standalone": true, "confirm": "wrong"}); code != 400 {
		t.Fatalf("recover with wrong confirm: %d %s", code, body)
	}
	if code, body := n2.api("POST", "/cluster/recover", map[string]any{"standalone": true, "confirm": "n2"}); code != 204 {
		t.Fatalf("recover: %d %s", code, body)
	}
	if _, err := n2.node.Store().Put(ctx, "/storage/after-recovery", []byte(`{}`), store.MustNotExist); err != nil {
		t.Fatalf("write after recovery: %v", err)
	}
	if _, err := n2.node.Store().Get(ctx, "/storage/keep"); err != nil {
		t.Fatalf("state lost in recovery: %v", err)
	}
	n2.apiJSON("GET", "/cluster/status", nil, &st)
	if st.Mode != "single" || st.Leader != "n2" || len(st.Nodes) != 1 {
		t.Fatalf("status after recovery: %+v", st)
	}
	e, _ := n2.node.Store().Get(ctx, store.KeyVMIDIndex(100))
	if !strings.Contains(string(e.Value), `"orphaned":true`) {
		t.Fatalf("n1's guest not orphaned: %s", e.Value)
	}
	// Survives a restart.
	n2.restart()
	if _, err := n2.node.Store().Get(ctx, "/storage/after-recovery"); err != nil {
		t.Fatal(err)
	}
}

// TestForwarding: a NodeLocal route for another node is proxied over mTLS
// with the principal; RBAC runs on the target; WebSockets are forwarded.
func TestForwarding(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2)
	tc.accept(n1, n2)
	tc.waitMembers(n2, 2)
	// n2 does not allow alice; n1 does.
	n2.rbac.allow["alice@pam"] = false

	var out map[string]string
	if code := n1.apiJSON("GET", "/nodes/n2/echo", nil, &out); code != 200 || out["node"] != "n2" || out["user"] != "root@pam" || out["method"] != "cluster" {
		t.Fatalf("forward root: %d %+v", code, out)
	}
	if code := n1.apiJSON("GET", "/nodes/n1/echo", nil, &out); code != 200 || out["node"] != "n1" || out["method"] != "peercred" {
		t.Fatalf("local: %d %+v", code, out)
	}
	// alice is allowed on n1 but the forwarded request is checked on n2.
	if code, _ := n1.api("GET", "/nodes/n1/echo", nil, "X-Test-User", "alice@pam"); code != 200 {
		t.Fatalf("alice local: %d", code)
	}
	if code, body := n1.api("GET", "/nodes/n2/echo", nil, "X-Test-User", "alice@pam"); code != 403 || !strings.Contains(string(body), "alice@pam") {
		t.Fatalf("alice forwarded must be denied by n2: %d %s", code, body)
	}
	if code, _ := n1.api("GET", "/nodes/n2/echo", nil, "X-Test-User", "bob@pam"); code != 403 {
		t.Fatalf("bob forwarded: %d", code)
	}
	if code, body := n1.api("GET", "/nodes/nope/echo", nil); code != 404 || !strings.Contains(string(body), "not_found") {
		t.Fatalf("unknown node: %d %s", code, body)
	}
	// A client-supplied forwarded-principal header is not trusted locally.
	if code, _ := n1.api("GET", "/nodes/n1/echo", nil, "X-Test-User", "bob@pam", auth.HdrForwarded, rootForwarded); code != 403 {
		t.Fatalf("header spoof locally: %d", code)
	}
	// and when forwarded, the real principal wins over a spoofed header.
	if code, _ := n1.api("GET", "/nodes/n2/echo", nil, "X-Test-User", "bob@pam", auth.HdrForwarded, rootForwarded); code != 403 {
		t.Fatalf("header spoof forwarded: %d", code)
	}

	// WebSocket through the forwarder.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(n1.http.URL, "http") + "/api/v1/nodes/n2/ws"
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_, msg, err := c.Read(ctx)
	if err != nil || string(msg) != "n2:root@pam:ping" {
		t.Fatalf("ws echo: %q %v", msg, err)
	}
	c.Close(websocket.StatusNormalClosure, "")

	// Offline target → node_offline.
	n2.close()
	waitFor(t, "n2 offline", 5*time.Second, func() bool {
		code, body := n1.api("GET", "/nodes/n2/echo", nil)
		return code == http.StatusBadGateway && strings.Contains(string(body), api.CodeNodeOffline)
	})

	// Fan-out hook.
	res := n1.node.Fanout(ctx, rootPrincipal(), "/nodes/n1/echo", time.Second)
	if len(res) != 2 {
		t.Fatalf("fanout: %+v", res)
	}
	for _, r := range res {
		switch r.Node {
		case "n1":
			if r.Status != 200 || !strings.Contains(string(r.Body), `"node":"n1"`) {
				t.Fatalf("fanout n1: %+v", r)
			}
		case "n2":
			if r.Err == nil {
				t.Fatalf("fanout n2 should be offline: %+v", r)
			}
		}
	}
}

// TestNodeScopedReimport: a candidate's own guest config, network and
// node-restricted storage survive the join; cluster-wide data is replaced.
func TestNodeScopedReimport(t *testing.T) {
	tc := newTestCluster(t)
	n1 := tc.add(1)
	n2 := tc.add(2, withAcceptInvitations("always")) // not fresh: it has resources
	ctx := context.Background()
	s2 := n2.node.Store()
	if _, err := n2.node.AllocVMID(ctx, 300, api.GuestQEMU, "keep", ""); err != nil {
		t.Fatal(err)
	}
	must := func(_ uint64, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s2.Put(ctx, store.KeyVM(300), []byte(`{"vmid":300,"node":"n2"}`), store.AnyRevision))
	must(s2.Put(ctx, store.KeyNetwork("n2", "br0"), []byte(`{"id":"br0"}`), store.AnyRevision))
	must(s2.Put(ctx, store.KeyStorage("only-n2"), []byte(`{"storage":"only-n2","nodes":["n2"]}`), store.AnyRevision))
	must(s2.Put(ctx, store.KeyStorage("shared"), []byte(`{"storage":"shared"}`), store.AnyRevision))
	must(s2.Put(ctx, store.KeyUser("eve@pam"), []byte(`{"userid":"eve@pam"}`), store.AnyRevision))
	must(n1.node.Store().Put(ctx, store.KeyStorage("shared"), []byte(`{"storage":"shared","from":"n1"}`), store.AnyRevision))

	tc.accept(n1, n2)
	tc.waitMembers(n2, 2)
	s1 := n1.node.Store()
	// n2 re-imports its node-scoped keys after it joined; membership can
	// converge before those writes reach n1 (flaky under -count=25).
	for _, k := range []string{store.KeyVM(300), store.KeyNetwork("n2", "br0"), store.KeyStorage("only-n2"), store.KeyVMIDIndex(300)} {
		waitFor(t, k+" re-imported on n1", 10*time.Second, func() bool {
			_, err := s1.Get(ctx, k)
			return err == nil
		})
	}
	if e, err := s1.Get(ctx, store.KeyStorage("shared")); err != nil || !strings.Contains(string(e.Value), `"from":"n1"`) {
		t.Fatalf("cluster-wide storage must come from the cluster: %s %v", e.Value, err)
	}
	if _, err := s1.Get(ctx, store.KeyUser("eve@pam")); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("candidate's users must be discarded: %v", err)
	}
	if err := s2.ReadBarrier(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Get(ctx, store.KeyUser("eve@pam")); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("n2 still has its old users: %v", err)
	}
	// The pre-join raft state was kept aside.
	if entries, _ := n2.node.Store().List(ctx, store.PrefixCA); len(entries) != 2 {
		t.Fatalf("CA docs on n2: %d", len(entries))
	}
}
