// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/config"
	"archmox.dev/archmox/internal/events"
	"archmox.dev/archmox/internal/server"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tailscale"
	"archmox.dev/archmox/internal/tasks"
	"archmox.dev/archmox/internal/version"
)

// LocalAPI is the part of the tailscaled LocalAPI the cluster uses. The
// real implementation is *tailscale.Client; tests use a fake tailnet.
type LocalAPI interface {
	Status(ctx context.Context) (*tailscale.Status, error)
	WhoIs(ctx context.Context, addr string) (*tailscale.WhoIs, error)
}

// Options configure Open. Only Config is required.
type Options struct {
	Config *config.Config
	Log    *slog.Logger
	// Tailscale defaults to the real LocalAPI client at Config.Tailscale.Socket.
	Tailscale LocalAPI
	// BindIP overrides the address the cluster port binds to (tests). By
	// default it is the node's Tailscale IPv4, or 127.0.0.1 when Tailscale
	// is not running.
	BindIP net.IP
	// RaftConfig may tune raft timing (tests use short timeouts).
	RaftConfig func(*raft.Config)
	// OfferTTL is the join offer / secret lifetime (default 10 min).
	OfferTTL time.Duration
	// ProbeInterval is how often members are probed for liveness (default 5s).
	ProbeInterval time.Duration
	// Version reported in hello and member records (default version.Version).
	Version string
}

// memberDoc is the replicated member record at /cluster/nodes/<name>.
type memberDoc struct {
	Name         string    `json:"node"`
	ID           string    `json:"id"`
	Addr         string    `json:"addr"` // raft/peer address ip:port
	TailscaleIP  string    `json:"tailscale_ip"`
	TailscaleDNS string    `json:"tailscale_dns,omitempty"`
	Fingerprint  string    `json:"fingerprint"`
	Version      string    `json:"version"`
	JoinedAt     time.Time `json:"joined_at"`
}

// clusterInfo is /cluster/info.
type clusterInfo struct {
	ClusterID string    `json:"cluster_id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

// Node is one archmoxd's cluster state: identity, PKI, the Raft instance,
// the peer listener, discovery and join state. It implements Service.
type Node struct {
	opts Options
	cfg  *config.Config
	log  *slog.Logger
	id   nodeIdentity
	pki  *pki
	tr   *transport
	ts   LocalAPI
	ip   net.IP
	dns  string
	addr string // own raft address

	dir     string // <state_dir>/cluster
	raftDir string // <state_dir>/cluster/raft

	// raft instance; swapped on join and recovery (guarded by rmu).
	rmu   sync.RWMutex
	raft  *raft.Raft
	fsm   *fsm
	logs  *raftboltdb.BoltStore
	snaps raft.SnapshotStore
	rt    *raft.NetworkTransport

	store      *Store
	memberHTTP *http.Client
	httpSrv    *http.Server

	// set by Module.Init
	deps   atomic.Pointer[server.Deps]
	api    atomic.Pointer[http.Handler]
	tasks  tasks.Manager
	events events.Bus

	disc  *discovery
	joins *joinState
	live  *liveness

	bg       context.CancelFunc
	bgWG     sync.WaitGroup
	startMu  sync.Mutex
	started  bool
	closed   atomic.Bool
	joinMu   sync.Mutex // serialises join / recover (raft restarts)
	vmidMu   sync.Mutex // serialises VMID allocation on this node
	selfOnce sync.Once
}

// OpenStore opens the replicated store under <state_dir>/cluster. On first
// start it bootstraps a single-voter Raft cluster with a fresh cluster ID.
// The returned store is a *Store; the cluster module reaches the Node
// through it.
func OpenStore(ctx context.Context, cfg *config.Config, log *slog.Logger) (store.Store, error) {
	n, err := Open(ctx, Options{Config: cfg, Log: log})
	if err != nil {
		return nil, err
	}
	return n.Store(), nil
}

// Open starts the node: identity, PKI, the cluster port and Raft. It does
// not start discovery (see Start); Close stops everything.
func Open(ctx context.Context, opts Options) (*Node, error) {
	if opts.Config == nil {
		return nil, errors.New("cluster: Options.Config is required")
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.OfferTTL <= 0 {
		opts.OfferTTL = 10 * time.Minute
	}
	if opts.ProbeInterval <= 0 {
		opts.ProbeInterval = 5 * time.Second
	}
	if opts.Version == "" {
		opts.Version = version.Version
	}
	cfg := opts.Config
	n := &Node{
		opts:    opts,
		cfg:     cfg,
		log:     opts.Log.With("mod", "cluster"),
		dir:     cfg.StateFile("cluster"),
		raftDir: cfg.StateFile("cluster", "raft"),
	}
	if opts.Tailscale != nil {
		n.ts = opts.Tailscale
	} else {
		n.ts = tailscale.New(cfg.Tailscale.Socket)
	}
	var err error
	if n.id, err = loadOrCreateIdentity(filepath.Join(n.dir, "node.json"), cfg.Node.Name); err != nil {
		return nil, err
	}
	p, havePKI, err := loadPKI(filepath.Join(n.dir, "pki"))
	if err != nil {
		return nil, err
	}
	n.pki = p

	// Address: Tailscale IPv4 when up, else loopback (§7.3).
	n.ip, n.dns = n.pickAddress(ctx)
	if opts.BindIP != nil {
		n.ip = opts.BindIP
	}
	n.addr = net.JoinHostPort(n.ip.String(), fmt.Sprint(cfg.Listen.ClusterPort))

	var seedCA *clusterCA
	if !havePKI {
		seedCA, err = newCA(n.clusterName())
		if err != nil {
			return nil, err
		}
		certPEM, err := seedCA.issue(&p.key.PublicKey, n.id.ID, n.certIPs(), n.certDNS())
		if err != nil {
			return nil, err
		}
		if err := p.install(certPEM, seedCA.pem); err != nil {
			return nil, err
		}
	}

	if n.tr, err = newTransport(n.ip, cfg.Listen.ClusterPort, p, n.log); err != nil {
		return nil, err
	}
	n.memberHTTP = n.tr.memberClient(15 * time.Second)
	n.store = &Store{n: n}
	n.disc = newDiscovery()
	n.joins = newJoinState()
	n.live = newLiveness()

	n.httpSrv = &http.Server{Handler: n.peerHandler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = n.httpSrv.Serve(n.tr.httpListener()) }()

	if err := n.openRaft(ctx, true); err != nil {
		n.Close()
		return nil, err
	}
	if seedCA != nil {
		if err := n.seed(ctx, seedCA); err != nil {
			n.Close()
			return nil, err
		}
	}
	n.catchUp(ctx, 10*time.Second)
	n.log.Info("cluster node ready", "node", n.id.Name, "id", n.id.ID, "addr", n.addr)
	return n, nil
}

// Store returns the replicated store.
func (n *Node) Store() *Store { return n.store }

func (n *Node) clusterName() string {
	if n.cfg.Cluster.Name != "" {
		return n.cfg.Cluster.Name
	}
	return n.cfg.Node.Name
}

// pickAddress reads the Tailscale status; falls back to loopback.
func (n *Node) pickAddress(ctx context.Context) (net.IP, string) {
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	st, err := n.ts.Status(tctx)
	if err != nil || st == nil || st.BackendState != "Running" || st.Self == nil {
		if err != nil {
			n.log.Warn("tailscale status unavailable; cluster port on loopback", "err", err)
		}
		return net.IPv4(127, 0, 0, 1), ""
	}
	for _, s := range st.Self.TailscaleIPs {
		if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
			return ip, strings.TrimSuffix(st.Self.DNSName, ".")
		}
	}
	return net.IPv4(127, 0, 0, 1), strings.TrimSuffix(st.Self.DNSName, "")
}

func (n *Node) certIPs() []net.IP {
	ips := []net.IP{n.ip}
	if lo := net.IPv4(127, 0, 0, 1); !n.ip.Equal(lo) {
		ips = append(ips, lo)
	}
	return ips
}

func (n *Node) certDNS() []string {
	d := []string{n.id.Name}
	if n.dns != "" {
		d = append(d, n.dns)
	}
	return d
}

// ---------------------------------------------------------------- raft

func (n *Node) raftConfig() *raft.Config {
	c := raft.DefaultConfig()
	c.LocalID = raft.ServerID(n.id.ID)
	c.LogOutput = &slogWriter{log: n.log.With("src", "raft")}
	c.LogLevel = "WARN"
	c.SnapshotThreshold = 4096
	c.TrailingLogs = 4096
	if n.opts.RaftConfig != nil {
		n.opts.RaftConfig(c)
	}
	return c
}

// openRaft opens the log/snapshot stores and starts a raft instance.
// bootstrap: when there is no existing state, bootstrap a single-voter
// cluster. With existing single-voter state and a changed address, the
// configuration is recovered with the new address (§7.3).
func (n *Node) openStores() (*raftboltdb.BoltStore, raft.SnapshotStore, *raft.NetworkTransport, error) {
	if err := os.MkdirAll(n.raftDir, 0o700); err != nil {
		return nil, nil, nil, err
	}
	logs, err := raftboltdb.New(raftboltdb.Options{Path: filepath.Join(n.raftDir, "raft.db")})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("raft log store: %w", err)
	}
	snaps, err := raft.NewFileSnapshotStore(n.raftDir, 3, &slogWriter{log: n.log.With("src", "raft-snap")})
	if err != nil {
		logs.Close()
		return nil, nil, nil, fmt.Errorf("raft snapshot store: %w", err)
	}
	// raft.Shutdown closes the transport it was given, so every raft
	// instance gets its own NetworkTransport over a fresh stream layer.
	rt := raft.NewNetworkTransport(n.tr.raftStream(), 3, 10*time.Second, &slogWriter{log: n.log.With("src", "raft-net")})
	n.rmu.Lock()
	if n.rt != nil {
		n.rt.Close()
	}
	n.rt = rt
	n.rmu.Unlock()
	return logs, snaps, rt, nil
}

func (n *Node) openRaft(ctx context.Context, bootstrap bool) error {
	logs, snaps, rt, err := n.openStores()
	if err != nil {
		return err
	}
	conf := n.raftConfig()
	hasState, err := raft.HasExistingState(logs, logs, snaps)
	if err != nil {
		logs.Close()
		return err
	}
	fresh := !hasState
	if hasState {
		// GetConfiguration mutates the config it is given (skipStartup),
		// so it gets its own copy.
		existing, err := raft.GetConfiguration(n.raftConfig(), newFSM(), logs, logs, snaps, rt)
		if err != nil {
			logs.Close()
			return fmt.Errorf("raft configuration: %w", err)
		}
		if len(existing.Servers) == 1 && string(existing.Servers[0].ID) == n.id.ID && string(existing.Servers[0].Address) != n.addr {
			n.log.Info("single-node address changed; recovering raft configuration", "old", existing.Servers[0].Address, "new", n.addr)
			rc := raft.Configuration{Servers: []raft.Server{{Suffrage: raft.Voter, ID: raft.ServerID(n.id.ID), Address: raft.ServerAddress(n.addr)}}}
			if err := raft.RecoverCluster(n.raftConfig(), newFSM(), logs, logs, snaps, rt, rc); err != nil {
				logs.Close()
				return fmt.Errorf("raft recover: %w", err)
			}
		}
	}
	f := newFSM()
	r, err := raft.NewRaft(conf, f, logs, logs, snaps, rt)
	if err != nil {
		logs.Close()
		return fmt.Errorf("raft: %w", err)
	}
	if fresh && bootstrap {
		rc := raft.Configuration{Servers: []raft.Server{{Suffrage: raft.Voter, ID: raft.ServerID(n.id.ID), Address: raft.ServerAddress(n.addr)}}}
		if err := r.BootstrapCluster(rc).Error(); err != nil && !errors.Is(err, raft.ErrCantBootstrap) {
			r.Shutdown()
			logs.Close()
			return fmt.Errorf("raft bootstrap: %w", err)
		}
	}
	n.rmu.Lock()
	if n.fsm != nil {
		n.fsm.moveWatchers(f)
	}
	n.raft, n.fsm, n.logs, n.snaps = r, f, logs, snaps
	n.rmu.Unlock()
	if fresh && bootstrap {
		if err := n.waitLeader(ctx, 30*time.Second); err != nil {
			return err
		}
	}
	return nil
}

// catchUp waits (bounded) for a leader and for the local FSM to have
// applied everything committed, so reads right after a restart see the
// persisted state. Without a leader (the other members are down) the node
// still comes up; reads then serve whatever the log replay produced.
func (n *Node) catchUp(ctx context.Context, timeout time.Duration) {
	if err := n.waitLeader(ctx, timeout); err != nil {
		n.log.Warn("no raft leader yet; store is read-only until the cluster has quorum")
		return
	}
	bctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := n.readBarrier(bctx); err != nil {
		n.log.Warn("catch-up read barrier", "err", err)
	}
}

// closeRaft shuts the raft instance down and closes its stores and
// network transport (the cluster port listener stays up).
func (n *Node) closeRaft() {
	n.rmu.Lock()
	r, logs, rt := n.raft, n.logs, n.rt
	n.raft, n.logs, n.rt = nil, nil, nil
	n.rmu.Unlock()
	if r != nil {
		if err := r.Shutdown().Error(); err != nil {
			n.log.Warn("raft shutdown", "err", err)
		}
	}
	if rt != nil {
		rt.Close()
	}
	if logs != nil {
		_ = logs.Close()
	}
}

func (n *Node) currentRaft() *raft.Raft {
	n.rmu.RLock()
	defer n.rmu.RUnlock()
	return n.raft
}

func (n *Node) currentFSM() *fsm {
	n.rmu.RLock()
	defer n.rmu.RUnlock()
	return n.fsm
}

func (n *Node) isLeader() bool {
	r := n.currentRaft()
	return r != nil && r.State() == raft.Leader
}

func (n *Node) leaderAddr() string {
	r := n.currentRaft()
	if r == nil {
		return ""
	}
	addr, _ := r.LeaderWithID()
	return string(addr)
}

func (n *Node) leaderID() string {
	r := n.currentRaft()
	if r == nil {
		return ""
	}
	_, id := r.LeaderWithID()
	return string(id)
}

// waitLeader blocks until a leader is known (any node) or the timeout.
func (n *Node) waitLeader(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if n.leaderAddr() != "" {
			return nil
		}
		if time.Now().After(deadline) {
			return noQuorum("no raft leader after %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// seed writes the first-start documents: cluster info, the CA and the
// local member record.
func (n *Node) seed(ctx context.Context, ca *clusterCA) error {
	keyPEM, err := keyToPEM(ca.key)
	if err != nil {
		return err
	}
	info := clusterInfo{ClusterID: newUUID(), Name: n.clusterName(), CreatedAt: time.Now().UTC()}
	ops := []store.Op{
		{Key: store.KeyClusterInfo, Value: mustJSON(info), ExpectRev: store.MustNotExist},
		{Key: store.KeyCACert, Value: ca.pem, ExpectRev: store.AnyRevision},
		{Key: store.KeyCAKey, Value: keyPEM, ExpectRev: store.AnyRevision},
		{Key: store.KeyClusterNode(n.id.Name), Value: mustJSON(n.selfDoc(time.Now().UTC())), ExpectRev: store.AnyRevision},
	}
	if _, err := n.store.Get(ctx, store.KeyClusterInfo); err == nil {
		// Raft state existed but the PKI was missing: keep the cluster id,
		// replace the CA.
		ops = ops[1:]
	}
	_, err = n.store.Txn(ctx, ops)
	return err
}

func (n *Node) selfDoc(joined time.Time) memberDoc {
	fp := ""
	if m := n.pki.material(); m != nil {
		fp = m.fingerprint
	}
	return memberDoc{
		Name: n.id.Name, ID: n.id.ID, Addr: n.addr, TailscaleIP: n.ip.String(), TailscaleDNS: n.dns,
		Fingerprint: fp, Version: n.opts.Version, JoinedAt: joined,
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// ---------------------------------------------------------------- members

func (n *Node) memberDocs() []memberDoc {
	var out []memberDoc
	for _, e := range n.currentFSM().list("/cluster/nodes/") {
		var d memberDoc
		if json.Unmarshal(e.Value, &d) == nil && d.Name != "" {
			out = append(out, d)
		}
	}
	return out
}

func (n *Node) memberByName(name string) (memberDoc, bool) {
	for _, d := range n.memberDocs() {
		if d.Name == name {
			return d, true
		}
	}
	return memberDoc{}, false
}

func (n *Node) memberByID(id string) (memberDoc, bool) {
	for _, d := range n.memberDocs() {
		if d.ID == id {
			return d, true
		}
	}
	return memberDoc{}, false
}

func (n *Node) info() clusterInfo {
	var ci clusterInfo
	if e, err := n.currentFSM().get(store.KeyClusterInfo); err == nil {
		_ = json.Unmarshal(e.Value, &ci)
	}
	return ci
}

// ---------------------------------------------------------------- lifecycle

// attach wires the module dependencies (tasks, events, API handler).
func (n *Node) attach(d *server.Deps) {
	n.deps.Store(d)
	n.tasks = d.Tasks
	n.events = d.Events
	if d.API != nil {
		h := d.API
		n.api.Store(&h)
	}
}

// Start launches the background loops: discovery, liveness probes, voter
// rebalancing, certificate renewal and self-record reconciliation.
func (n *Node) Start(ctx context.Context) error {
	n.startMu.Lock()
	defer n.startMu.Unlock()
	if n.started {
		return nil
	}
	n.started = true
	bctx, cancel := context.WithCancel(context.Background())
	n.bg = cancel
	n.bgWG.Add(1)
	go n.loops(bctx)
	return nil
}

func (n *Node) loops(ctx context.Context) {
	defer n.bgWG.Done()
	n.reconcileSelf(ctx)
	disc := time.NewTicker(n.cfg.Cluster.Discovery.Interval.D())
	probe := time.NewTicker(n.opts.ProbeInterval)
	defer disc.Stop()
	defer probe.Stop()
	if n.cfg.Cluster.Discovery.Enabled {
		n.runDiscovery(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-disc.C:
			if n.cfg.Cluster.Discovery.Enabled {
				n.runDiscovery(ctx)
			}
			n.renewCertIfNeeded(ctx)
		case <-probe.C:
			n.probeMembers(ctx)
			if n.isLeader() {
				n.rebalanceVoters(ctx)
			}
			n.reconcileSelf(ctx)
		}
	}
}

// reconcileSelf keeps /cluster/nodes/<self> current (address, fingerprint,
// version) once there is a leader.
func (n *Node) reconcileSelf(ctx context.Context) {
	if n.leaderAddr() == "" {
		return
	}
	e, err := n.store.Get(ctx, store.KeyClusterNode(n.id.Name))
	if err != nil {
		return
	}
	var cur memberDoc
	if json.Unmarshal(e.Value, &cur) != nil || cur.ID != n.id.ID {
		return
	}
	want := n.selfDoc(cur.JoinedAt)
	if cur == want {
		return
	}
	if _, err := n.store.Put(ctx, store.KeyClusterNode(n.id.Name), mustJSON(want), e.Revision); err != nil {
		n.log.Debug("reconcile self record", "err", err)
	}
}

// Close stops loops, raft, the peer server and the listener.
func (n *Node) Close() {
	if n.closed.Swap(true) {
		return
	}
	n.startMu.Lock()
	if n.bg != nil {
		n.bg()
	}
	n.startMu.Unlock()
	n.bgWG.Wait()
	n.closeRaft()
	if n.httpSrv != nil {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = n.httpSrv.Shutdown(cctx)
		cancel()
	}
	if n.tr != nil {
		n.tr.close()
	}
	if n.memberHTTP != nil {
		if t, ok := n.memberHTTP.Transport.(*http.Transport); ok {
			t.CloseIdleConnections()
		}
	}
}

// slogWriter routes raft's text log lines to slog.
type slogWriter struct{ log *slog.Logger }

func (w *slogWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line == "" {
			continue
		}
		switch {
		case strings.Contains(line, "[ERROR]"):
			w.log.Warn(line)
		case strings.Contains(line, "[WARN]"):
			w.log.Info(line)
		default:
			w.log.Debug(line)
		}
	}
	return len(p), nil
}

// ---------------------------------------------------------------- Service: identity and status

func (n *Node) LocalName() string { return n.id.Name }
func (n *Node) LocalID() string   { return n.id.ID }

func (n *Node) IsMember(node string) bool {
	_, ok := n.memberByName(node)
	return ok
}

// Members lists the cluster members with their raft role and liveness.
func (n *Node) Members(_ context.Context) ([]api.ClusterNode, error) {
	docs := n.memberDocs()
	roles := map[string]api.ClusterRole{}
	if r := n.currentRaft(); r != nil {
		if cf := r.GetConfiguration(); cf.Error() == nil {
			for _, s := range cf.Configuration().Servers {
				role := api.RoleNonvoter
				if s.Suffrage == raft.Voter {
					role = api.RoleVoter
				}
				roles[string(s.ID)] = role
			}
		}
	}
	leader := n.leaderID()
	out := make([]api.ClusterNode, 0, len(docs))
	for _, d := range docs {
		role, ok := roles[d.ID]
		if !ok {
			role = api.RoleNonvoter
		}
		out = append(out, api.ClusterNode{
			Name: d.Name, ID: d.ID, TailscaleIP: d.TailscaleIP, TailscaleDNS: d.TailscaleDNS,
			Role: role, Leader: d.ID == leader, Online: d.ID == n.id.ID || n.live.online(d.ID),
			Version: d.Version, Fingerprint: d.Fingerprint, JoinedAt: d.JoinedAt,
		})
	}
	return out, nil
}

// Status is GET /cluster/status.
func (n *Node) Status(ctx context.Context) (api.ClusterStatus, error) {
	nodes, _ := n.Members(ctx)
	ci := n.info()
	st := api.ClusterStatus{ClusterID: ci.ClusterID, Name: ci.Name, Mode: "cluster", Nodes: nodes, Policy: n.policy()}
	if len(nodes) <= 1 {
		st.Mode = "single"
	}
	if lid := n.leaderID(); lid != "" {
		st.Quorate = true
		if d, ok := n.memberByID(lid); ok {
			st.Leader = d.Name
		}
	}
	return st, nil
}

// policy is the read-only view of the join/discovery settings of this
// node's config (ClusterStatus.policy, shown by the UI).
func (n *Node) policy() *api.ClusterPolicy {
	c := n.cfg.Cluster
	p := &api.ClusterPolicy{
		AutoAccept:        c.AutoAccept,
		AcceptInvitations: c.Join.AcceptInvitations,
		DiscoveryEnabled:  c.Discovery.Enabled,
		DiscoveryTags:     append([]string(nil), c.Discovery.Tags...),
		MaxVoters:         c.MaxVoters,
	}
	if d := c.Discovery.Interval.D(); d > 0 {
		p.DiscoveryInterval = d.String()
	}
	return p
}

func (n *Node) nowUTC() time.Time { return time.Now().UTC() }
