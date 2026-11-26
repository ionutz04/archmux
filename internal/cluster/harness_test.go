// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/raft"

	"archmox.dev/archmox/internal/access"
	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/auth"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/system"
	"archmox.dev/archmox/internal/tailscale"
	"archmox.dev/archmox/internal/tasks"
)

// ---------------------------------------------------------------- fake tailnet

// fakeTailnet is a shared view of a tailnet: IP -> peer. Each node sees
// itself as Self and the others as Peer.
type fakeTailnet struct {
	mu    sync.Mutex
	peers map[string]tailscale.Peer
}

func newFakeTailnet() *fakeTailnet { return &fakeTailnet{peers: map[string]tailscale.Peer{}} }

func (f *fakeTailnet) add(ip, name string, tags ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peers[ip] = tailscale.Peer{ID: "n" + ip, HostName: name, DNSName: name + ".example.ts.net.", TailscaleIPs: []string{ip}, Tags: tags, Online: true}
}

func (f *fakeTailnet) setOnline(ip string, online bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.peers[ip]
	p.Online = online
	f.peers[ip] = p
}

func (f *fakeTailnet) setTags(ip string, tags ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.peers[ip]
	p.Tags = tags
	f.peers[ip] = p
}

type fakeLocalAPI struct {
	net  *fakeTailnet
	self string
}

func (f *fakeLocalAPI) Status(context.Context) (*tailscale.Status, error) {
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	st := &tailscale.Status{BackendState: "Running", Peer: map[string]tailscale.Peer{}}
	for ip, p := range f.net.peers {
		p := p
		if ip == f.self {
			st.Self = &p
			continue
		}
		st.Peer[p.PublicKey+ip] = p
	}
	if st.Self == nil {
		return nil, fmt.Errorf("self %s not in fake tailnet", f.self)
	}
	return st, nil
}

func (f *fakeLocalAPI) WhoIs(_ context.Context, addr string) (*tailscale.WhoIs, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	p, ok := f.net.peers[host]
	if !ok {
		return nil, fmt.Errorf("whois %s: no such peer", host)
	}
	w := &tailscale.WhoIs{}
	w.Node = &struct {
		ID        int64    `json:"ID"`
		Name      string   `json:"Name"`
		Tags      []string `json:"Tags"`
		Addresses []string `json:"Addresses"`
	}{Name: p.DNSName, Tags: p.Tags, Addresses: p.TailscaleIPs}
	return w, nil
}

// ---------------------------------------------------------------- test auth

// testAuth: root over peercred; a forwarded principal only when the
// transport says the request came from a member (ConnInfo.ClusterPeer).
// A local request may impersonate a user with X-Test-User (test only).
type testAuth struct{}

func (testAuth) Authenticate(_ context.Context, r *http.Request, ci auth.ConnInfo) (auth.Principal, error) {
	if ci.ClusterPeer != "" {
		if h := r.Header.Get(auth.HdrForwarded); h != "" {
			if p, err := auth.DecodeForwarded(h); err == nil {
				return p, nil
			}
		}
		return auth.Principal{}, api.Unauthorized("forwarded request without principal")
	}
	if ci.PeerUID == 0 {
		if u := r.Header.Get("X-Test-User"); u != "" {
			return auth.Principal{UserID: u, Method: auth.MethodTicket}, nil
		}
		return auth.Principal{UserID: "root@pam", Method: auth.MethodPeerCred}, nil
	}
	return auth.Principal{}, api.Unauthorized("authentication required")
}

// rootForwarded is a well-formed forwarded-principal header for root@pam,
// used to check that a spoofed header is never trusted.
var rootForwarded, _ = auth.EncodeForwarded(auth.Principal{UserID: "root@pam"})

// testRBAC allows root everything and the listed users everything else.
type testRBAC struct{ allow map[string]bool }

func (c testRBAC) Check(_ context.Context, p auth.Principal, path string, _ []auth.Priv, _ bool) error {
	if p.IsRoot() || c.allow[p.UserID] {
		return nil
	}
	return api.Forbidden("permission check failed for %s on %s", p.UserID, path)
}
func (c testRBAC) Privileges(context.Context, auth.Principal, string) ([]auth.Priv, error) {
	return nil, nil
}
func (c testRBAC) Permissions(context.Context, auth.Principal) (map[string][]auth.Priv, error) {
	return nil, nil
}

// echoModule has a NodeLocal JSON route and a NodeLocal WebSocket route.
type echoModule struct{ server.NopModule }

func (echoModule) Routes(r server.Router) {
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/echo", NodeLocal: true,
		Perm: server.Perm{Path: "/nodes/{node}", Privs: []auth.Priv{auth.SysAudit}},
		Handler: func(req *server.Request) (any, error) {
			return map[string]string{"node": req.Node, "user": req.Principal.UserID, "method": string(req.Principal.Method)}, nil
		}})
	r.Add(server.Route{Method: "GET", Pattern: "/nodes/{node}/ws", NodeLocal: true, Raw: true,
		Perm: server.Perm{Path: "/nodes/{node}", Privs: []auth.Priv{auth.SysAudit}},
		Handler: func(req *server.Request) (any, error) {
			c, err := websocket.Accept(req.W, req.HTTP, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return nil, err
			}
			defer c.CloseNow()
			ctx := req.Context()
			for {
				typ, data, err := c.Read(ctx)
				if err != nil {
					return nil, nil
				}
				if err := c.Write(ctx, typ, []byte(req.Node+":"+req.Principal.UserID+":"+string(data))); err != nil {
					return nil, nil
				}
			}
		}})
}

// ---------------------------------------------------------------- test cluster

type testNode struct {
	t    *testing.T
	name string
	ip   string
	cfg  *config.Config
	dir  string
	tn   *fakeTailnet
	port int

	node *Node
	srv  *server.Server
	tm   *tasks.LocalManager
	bus  events.Bus
	http *httptest.Server // the node's API (as root over "peercred")
	rbac testRBAC
	stop context.CancelFunc
	// realAccess wires the real access module (WP-auth) as authenticator
	// and RBAC checker instead of testAuth/testRBAC.
	realAccess bool
}

type testCluster struct {
	t     *testing.T
	tn    *fakeTailnet
	port  int
	nodes []*testNode
	// realAccess: nodes use the real access module (see testNode).
	realAccess bool
}

// freePort returns a port that is free on 127.0.0.1-127.0.0.8 (every test
// node listens on 127.0.0.<i> with the same cluster port). It is picked
// below the kernel's ephemeral range: a port from ":0" is ephemeral and
// can meanwhile be the source port of an outgoing connection from
// 127.0.0.2, which made a later listen there fail with EADDRINUSE
// (flaky TestJoinDeclined).
func freePort(t *testing.T) int {
	t.Helper()
	for attempt := 0; attempt < 200; attempt++ {
		port := 20000 + rand.IntN(12000) // 20000-31999, below 32768
		ok := true
		var lns []net.Listener
		for i := 1; i <= 8 && ok; i++ {
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.%d:%d", i, port))
			if err != nil {
				ok = false
				break
			}
			lns = append(lns, ln)
		}
		for _, ln := range lns {
			ln.Close()
		}
		if ok {
			return port
		}
	}
	t.Fatal("no free cluster port on 127.0.0.1-8")
	return 0
}

func testLogger(t *testing.T) *slog.Logger {
	if os.Getenv("ARCHMOX_TEST_DEBUG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.DiscardHandler)
}

func fastRaft(c *raft.Config) {
	c.HeartbeatTimeout = 100 * time.Millisecond
	c.ElectionTimeout = 100 * time.Millisecond
	c.LeaderLeaseTimeout = 50 * time.Millisecond
	c.CommitTimeout = 5 * time.Millisecond
}

func newTestCluster(t *testing.T) *testCluster {
	t.Helper()
	return &testCluster{t: t, tn: newFakeTailnet(), port: freePort(t)}
}

type nodeOpt func(*config.Config)

func withAutoAccept(v string) nodeOpt { return func(c *config.Config) { c.Cluster.AutoAccept = v } }
func withAcceptInvitations(v string) nodeOpt {
	return func(c *config.Config) { c.Cluster.Join.AcceptInvitations = v }
}
func withMaxVoters(v int) nodeOpt { return func(c *config.Config) { c.Cluster.MaxVoters = v } }

// add creates node i (name n<i>, ip 127.0.0.<i>) tagged tag:archmox and starts it.
func (tc *testCluster) add(i int, opts ...nodeOpt) *testNode {
	tc.t.Helper()
	name := fmt.Sprintf("n%d", i)
	ip := fmt.Sprintf("127.0.0.%d", i)
	tc.tn.add(ip, name, config.DefaultDiscoveryTag)
	n := &testNode{t: tc.t, name: name, ip: ip, dir: tc.t.TempDir(), tn: tc.tn, port: tc.port, rbac: testRBAC{allow: map[string]bool{"alice@pam": true}}, realAccess: tc.realAccess}
	n.cfg = config.Defaults()
	n.cfg.Node.Name = name
	n.cfg.Paths.StateDir = n.dir
	n.cfg.Listen.ClusterPort = tc.port
	n.cfg.Cluster.Discovery.Interval = config.Duration(200 * time.Millisecond)
	n.cfg.Tasks.KeepFor = config.Duration(time.Hour)
	for _, o := range opts {
		o(n.cfg)
	}
	n.start()
	tc.nodes = append(tc.nodes, n)
	tc.t.Cleanup(n.close)
	return n
}

func (n *testNode) start() {
	n.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	n.stop = cancel
	node, err := Open(ctx, Options{
		Config: n.cfg, Log: testLogger(n.t).With("node", n.name),
		Tailscale: &fakeLocalAPI{net: n.tn, self: n.ip}, BindIP: net.ParseIP(n.ip),
		RaftConfig: fastRaft, OfferTTL: 5 * time.Second, ProbeInterval: 100 * time.Millisecond, Version: "test",
	})
	if err != nil {
		n.t.Fatalf("%s: open: %v", n.name, err)
	}
	n.node = node
	n.bus = events.NewBus()
	n.tm, err = tasks.Open(tasks.Options{Dir: n.cfg.StateFile("tasks"), Node: n.name, Store: node.Store(), Events: n.bus, Log: testLogger(n.t)})
	if err != nil {
		n.t.Fatal(err)
	}
	deps := &server.Deps{Config: n.cfg, Node: n.name, Store: node.Store(), Tasks: n.tm, Events: n.bus, RBAC: n.rbac, Log: testLogger(n.t)}
	mod := NewModule()
	// The system module serves /cluster/resources and /cluster/tasks with
	// the cluster fan-out wired as in cmd/archmoxd.
	sys := system.NewModule()
	sys.SetClusterResourceSource(node.RemoteResources)
	sys.SetClusterTaskSource(node.RemoteTasks)
	if n.realAccess {
		am := access.NewModule()
		deps.RBAC = am
		n.srv = server.New(deps, am, am, sys, mod, echoModule{})
	} else {
		n.srv = server.New(deps, testAuth{}, sys, mod, echoModule{})
	}
	n.srv.Forward = mod.Service().Forward
	if err := n.srv.Init(ctx); err != nil {
		n.t.Fatal(err)
	}
	if err := n.srv.Start(ctx); err != nil {
		n.t.Fatal(err)
	}
	h := n.srv.Handler()
	n.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(server.WithConnInfo(r.Context(), auth.ConnInfo{PeerUID: 0})))
	}))
}

// close stops the node (simulating a crash from the cluster's point of view).
func (n *testNode) close() {
	if n.node == nil {
		return
	}
	n.http.Close()
	n.srv.Stop(context.Background())
	cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = n.tm.Close(cctx)
	cancel()
	n.stop()
	n.node = nil
}

// restart reopens the node from its on-disk state.
func (n *testNode) restart() {
	n.close()
	n.start()
}

// api performs a request against the node's API as root (or X-Test-User).
func (n *testNode) api(method, path string, body any, headers ...string) (int, []byte) {
	n.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, n.http.URL+server.Prefix+path, rd)
	if err != nil {
		n.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		n.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (n *testNode) apiJSON(method, path string, body, out any) int {
	n.t.Helper()
	code, b := n.api(method, path, body)
	if out != nil && code < 300 && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			n.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return code
}

// waitTask waits for a task and fails the test unless it ended ok.
func (n *testNode) waitTask(upid api.UPID) api.Task {
	n.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	task, err := n.tm.Wait(ctx, upid)
	if err != nil {
		n.t.Fatalf("wait %s: %v", upid, err)
	}
	if task.Status != api.TaskOK {
		lines, _, _ := n.tm.Log(ctx, upid, 0, 0)
		var sb strings.Builder
		for _, l := range lines {
			sb.WriteString(l.T + "\n")
		}
		n.t.Fatalf("task %s ended %s: %s\n%s", upid, task.Status, task.ExitStatus, sb.String())
	}
	return task
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// joinAll accepts every pending node on the leader and waits for the
// cluster to have want members.
func (tc *testCluster) leader() *testNode {
	for _, n := range tc.nodes {
		if n.node != nil && n.node.isLeader() {
			return n
		}
	}
	return nil
}

func (tc *testCluster) waitLeader() *testNode {
	tc.t.Helper()
	var l *testNode
	waitFor(tc.t, "a leader", 15*time.Second, func() bool { l = tc.leader(); return l != nil })
	return l
}

func (tc *testCluster) waitMembers(n *testNode, want int) {
	tc.t.Helper()
	waitFor(tc.t, fmt.Sprintf("%d members on %s", want, n.name), 30*time.Second, func() bool {
		return len(n.node.memberDocs()) == want
	})
}

// accept discovers and accepts candidate on leader, waiting for the join task.
func (tc *testCluster) accept(leader, candidate *testNode) {
	tc.t.Helper()
	var pending []api.PendingNode
	waitFor(tc.t, candidate.name+" pending on "+leader.name, 15*time.Second, func() bool {
		pending = nil
		leader.apiJSON("POST", "/cluster/discovery/scan", nil, &pending)
		for _, p := range pending {
			if p.Name == candidate.name && p.State == api.PendingDiscovered {
				return true
			}
		}
		return false
	})
	var ref api.TaskRef
	if code := leader.apiJSON("POST", "/cluster/pending/"+candidate.node.id.ID+"/accept", nil, &ref); code != http.StatusAccepted {
		tc.t.Fatalf("accept: status %d", code)
	}
	leader.waitTask(ref.UPID)
}

func roles(n *testNode) map[string]api.ClusterRole {
	m := map[string]api.ClusterRole{}
	members, _ := n.node.Members(context.Background())
	for _, x := range members {
		m[x.Name] = x.Role
	}
	return m
}
