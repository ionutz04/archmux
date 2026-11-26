// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package cluster

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/raft"

	"archmox.dev/archmox/internal/api"
	"archmox.dev/archmox/internal/store"
	"archmox.dev/archmox/internal/tasks"
)

// Wire types of the join handshake (OpenAPI JoinOffer, JoinRequest, JoinResponse).

type joinOffer struct {
	OfferID           string    `json:"offer_id"`
	ClusterID         string    `json:"cluster_id"`
	ClusterName       string    `json:"cluster_name"`
	CACert            string    `json:"ca_cert"`
	JoinSecret        string    `json:"join_secret"`
	LeaderAddr        string    `json:"leader_addr"`
	LeaderFingerprint string    `json:"leader_fingerprint"`
	ExpiresAt         time.Time `json:"expires_at"`
}

type joinOfferReply struct {
	State string `json:"state"` // accepted | await_consent | declined
}

type joinRequest struct {
	OfferID    string                `json:"offer_id"`
	JoinSecret string                `json:"join_secret"`
	CSR        string                `json:"csr"`
	Node       api.Node              `json:"node"`
	Guests     []api.GuestIndexEntry `json:"guests"`
}

type joinPeer struct {
	ID   string `json:"id"`
	Addr string `json:"addr"`
}

type joinResponse struct {
	NodeCert  string          `json:"node_cert"`
	CACert    string          `json:"ca_cert"`
	Role      api.ClusterRole `json:"role"`
	Peers     []joinPeer      `json:"peers"`
	ClusterID string          `json:"cluster_id"`
}

type joinDecline struct {
	OfferID string `json:"offer_id"`
}

// offer is the leader's record of an outstanding join offer.
type offer struct {
	id          string
	secret      string
	candidateID string
	candidate   string // name
	candidateFP string
	addr        string
	role        string
	expires     time.Time
	used        bool
	done        chan struct{}
	err         error
	joined      memberDoc
}

// invitation is a candidate's record of an offer waiting for local consent
// (or being executed).
type invitation struct {
	api.Invitation
	offer joinOffer
	ca    *x509.Certificate
}

type joinState struct {
	mu          sync.Mutex
	offers      map[string]*offer
	invitations map[string]*invitation
}

func newJoinState() *joinState {
	return &joinState{offers: map[string]*offer{}, invitations: map[string]*invitation{}}
}

func newSecret() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ---------------------------------------------------------------- leader RPC

// leaderArgs is the request body of POST /peer/v1/leader/{op}.
type leaderArgs struct {
	ID    string `json:"id,omitempty"`
	Node  string `json:"node,omitempty"`
	User  string `json:"user,omitempty"`
	Role  string `json:"role,omitempty"`
	All   bool   `json:"all,omitempty"`
	Force bool   `json:"force,omitempty"`
}

// leaderCall runs a leader-only operation on the current leader.
func (n *Node) leaderCall(ctx context.Context, op string, args leaderArgs, out any) error {
	addr := n.leaderAddr()
	if addr == "" {
		return noQuorum("no leader known")
	}
	if err := n.peerJSON(ctx, n.memberHTTP, http.MethodPost, addr, "/peer/v1/leader/"+op, args, out); err != nil {
		var ae *api.Error
		if errors.As(err, &ae) {
			return ae
		}
		return api.Errorf(http.StatusServiceUnavailable, api.CodeNodeOffline, "leader %s: %v", addr, err)
	}
	return nil
}

// ---------------------------------------------------------------- leader side

// Accept starts the join of a pending node (task "clusterjoin" on the leader).
func (n *Node) Accept(ctx context.Context, id string, user string) (api.UPID, error) {
	return n.AcceptRole(ctx, id, user, "auto")
}

// AcceptRole is Accept with the requested raft role (auto|voter|nonvoter).
func (n *Node) AcceptRole(ctx context.Context, id, user, role string) (api.UPID, error) {
	switch role {
	case "", "auto":
		role = "auto"
	case "voter", "nonvoter":
	default:
		return "", api.BadRequest("role must be auto, voter or nonvoter")
	}
	if !n.isLeader() {
		var out api.TaskRef
		if err := n.leaderCall(ctx, "accept", leaderArgs{ID: id, User: user, Role: role}, &out); err != nil {
			return "", err
		}
		return out.UPID, nil
	}
	return n.acceptLocal(ctx, id, user, role)
}

func (n *Node) acceptLocal(ctx context.Context, id, user, role string) (api.UPID, error) {
	if n.tasks == nil {
		return "", api.Unavailable("cluster module not initialised")
	}
	e, ok := n.disc.get(id)
	if !ok {
		return "", api.NotFound("pending node %s not found", id)
	}
	switch e.State {
	case api.PendingDiscovered, api.PendingAwaitConsent:
	case api.PendingJoining:
		return "", api.Conflict("node %s is already joining", e.Name)
	case api.PendingRejected:
		return "", api.Conflict("node %s is rejected; unreject it first", e.Name)
	default:
		return "", api.Conflict("node %s is incompatible: %s", e.Name, e.Reason)
	}
	memberName := map[string]bool{}
	for _, m := range n.memberDocs() {
		memberName[m.Name] = true
	}
	if reason, conflicts := n.compatibility(e.hello, memberName); reason != "" {
		n.disc.mu.Lock()
		if cur, ok := n.disc.pending[id]; ok {
			cur.State, cur.Reason, cur.Conflicts = api.PendingIncompatible, reason, conflicts
		}
		n.disc.mu.Unlock()
		return "", api.Conflict("node %s is incompatible: %s", e.Name, reason)
	}
	if !n.disc.setState(id, api.PendingJoining, "") {
		return "", api.NotFound("pending node %s not found", id)
	}
	if user == "" {
		user = "root@pam"
	}
	upid, err := n.tasks.Start(ctx, tasks.Spec{Type: "clusterjoin", ID: e.Name, User: user}, func(tctx context.Context, log tasks.Logger) error {
		err := n.runJoin(tctx, log, e, role)
		if err != nil {
			n.disc.setState(id, api.PendingDiscovered, "")
		} else {
			n.disc.remove(id)
		}
		if cur, ok := n.disc.get(id); ok {
			n.publish("cluster.pending", id, cur.PendingNode)
		}
		return err
	})
	if err != nil {
		n.disc.setState(id, api.PendingDiscovered, "")
		return "", err
	}
	if cur, ok := n.disc.get(id); ok {
		n.publish("cluster.pending", id, cur.PendingNode)
	}
	return upid, nil
}

// runJoin is the leader's clusterjoin task: send the offer, wait for the
// candidate to complete /peer/v1/join, then integrate it.
func (n *Node) runJoin(ctx context.Context, log tasks.Logger, e *pendingEntry, role string) error {
	ci := n.info()
	m := n.pki.material()
	o := &offer{
		id: newUUID(), secret: newSecret(), candidateID: e.ID, candidate: e.Name, candidateFP: e.Fingerprint,
		addr: e.addr, role: role, expires: time.Now().Add(n.opts.OfferTTL), done: make(chan struct{}),
	}
	n.joins.mu.Lock()
	n.joins.offers[o.id] = o
	n.joins.mu.Unlock()
	defer func() {
		n.joins.mu.Lock()
		delete(n.joins.offers, o.id)
		n.joins.mu.Unlock()
	}()

	log.Printf("sending join offer to %s (%s)", e.Name, e.addr)
	hc := n.tr.pinnedClient(e.Fingerprint, nil, 15*time.Second)
	body := joinOffer{
		OfferID: o.id, ClusterID: ci.ClusterID, ClusterName: ci.Name, CACert: string(m.caPEM),
		JoinSecret: o.secret, LeaderAddr: n.addr, LeaderFingerprint: m.fingerprint, ExpiresAt: o.expires,
	}
	var reply joinOfferReply
	if err := n.peerJSON(ctx, hc, http.MethodPost, e.addr, "/peer/v1/join-offer", body, &reply); err != nil {
		return fmt.Errorf("join offer refused by %s: %w", e.Name, err)
	}
	switch reply.State {
	case "accepted":
		log.Printf("%s accepted the offer; waiting for its join request", e.Name)
	case "await_consent":
		n.disc.setState(e.ID, api.PendingAwaitConsent, "waiting for approval on "+e.Name)
		if cur, ok := n.disc.get(e.ID); ok {
			n.publish("cluster.pending", e.ID, cur.PendingNode)
		}
		log.Printf("%s requires local approval of the invitation (archmox cluster invitations on that node)", e.Name)
	default:
		return fmt.Errorf("%s declined the join offer", e.Name)
	}
	select {
	case <-o.done:
	case <-time.After(time.Until(o.expires)):
		return fmt.Errorf("join offer to %s expired", e.Name)
	case <-ctx.Done():
		return ctx.Err()
	}
	if o.err != nil {
		return o.err
	}
	log.Printf("%s added to raft as %s; waiting for it to come up", e.Name, o.joined.ID)
	deadline := time.Now().Add(60 * time.Second)
	for !n.probeOne(ctx, o.joined) {
		if time.Now().After(deadline) {
			log.Printf("warning: %s has not answered as a member yet", e.Name)
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	n.rebalanceVoters(ctx)
	n.publish("cluster.member", e.Name, map[string]any{"node": e.Name, "id": o.joined.ID, "action": "joined"})
	log.Printf("node %s joined the cluster", e.Name)
	return nil
}

// handleJoin is POST /peer/v1/join on the leader.
func (n *Node) handleJoin(ctx context.Context, pi peerInfo, req joinRequest) (*joinResponse, error) {
	if !n.isLeader() {
		return nil, noQuorum("not the leader")
	}
	n.joins.mu.Lock()
	o, ok := n.joins.offers[req.OfferID]
	if ok {
		switch {
		case o.used:
			ok = false
		case time.Now().After(o.expires):
			ok = false
		case subtle.ConstantTimeCompare([]byte(o.secret), []byte(req.JoinSecret)) != 1:
			ok = false
		case pi.fingerprint == "" || pi.fingerprint != o.candidateFP:
			ok = false
		}
		if ok {
			o.used = true
		}
	}
	n.joins.mu.Unlock()
	if !ok {
		return nil, api.Forbidden("invalid, expired or used join offer")
	}
	fail := func(err error) (*joinResponse, error) {
		o.err = err
		close(o.done)
		return nil, err
	}
	if req.Node.Name != o.candidate || req.Node.ID != o.candidateID {
		return fail(api.BadRequest("join request does not match the offer"))
	}
	ca, err := n.loadCA()
	if err != nil {
		return fail(err)
	}
	var ips []net.IP
	if ip := net.ParseIP(req.Node.TailscaleIP); ip != nil {
		ips = append(ips, ip)
	}
	if host, _, err := net.SplitHostPort(o.addr); err == nil {
		if ip := net.ParseIP(host); ip != nil {
			ips = append(ips, ip)
		}
	}
	certPEM, err := ca.sign([]byte(req.CSR), o.candidateID, ips, []string{req.Node.Name, req.Node.TailscaleDNS})
	if err != nil {
		return fail(api.BadRequest("csr: %v", err))
	}
	// Membership record and the candidate's guest index entries, atomically.
	doc := memberDoc{
		Name: o.candidate, ID: o.candidateID, Addr: o.addr, TailscaleIP: req.Node.TailscaleIP, TailscaleDNS: req.Node.TailscaleDNS,
		Fingerprint: "", Version: req.Node.Version, JoinedAt: n.nowUTC(),
	}
	if leaf, err := parseCertPEM(certPEM); err == nil {
		doc.Fingerprint = fingerprintOf(leaf)
	}
	ops := []store.Op{{Key: store.KeyClusterNode(o.candidate), Value: mustJSON(doc), ExpectRev: store.MustNotExist}}
	for _, g := range req.Guests {
		if g.VMID < api.MinVMID || g.VMID > api.MaxVMID {
			return fail(api.BadRequest("invalid vmid %d in join request", g.VMID))
		}
		g.Node = o.candidate
		ops = append(ops, store.Op{Key: store.KeyVMIDIndex(int(g.VMID)), Value: mustJSON(g), ExpectRev: store.MustNotExist})
	}
	if _, err := n.store.Txn(ctx, ops); err != nil {
		return fail(err)
	}
	r := n.currentRaft()
	if r == nil {
		return fail(noQuorum("raft is not running"))
	}
	var fut raft.IndexFuture
	role := api.RoleNonvoter
	if o.role == "voter" {
		fut = r.AddVoter(raft.ServerID(o.candidateID), raft.ServerAddress(o.addr), 0, 10*time.Second)
		role = api.RoleVoter
	} else {
		fut = r.AddNonvoter(raft.ServerID(o.candidateID), raft.ServerAddress(o.addr), 0, 10*time.Second)
	}
	if err := fut.Error(); err != nil {
		_ = n.store.Delete(ctx, store.KeyClusterNode(o.candidate), store.AnyRevision)
		return fail(noQuorum("raft add server: %v", err))
	}
	resp := &joinResponse{NodeCert: string(certPEM), CACert: string(ca.pem), Role: role, ClusterID: n.info().ClusterID}
	if cf := r.GetConfiguration(); cf.Error() == nil {
		for _, s := range cf.Configuration().Servers {
			resp.Peers = append(resp.Peers, joinPeer{ID: string(s.ID), Addr: string(s.Address)})
		}
	}
	o.joined = doc
	close(o.done)
	return resp, nil
}

// handleJoinDecline is POST /peer/v1/join-decline from the candidate.
func (n *Node) handleJoinDecline(pi peerInfo, d joinDecline) error {
	n.joins.mu.Lock()
	defer n.joins.mu.Unlock()
	o, ok := n.joins.offers[d.OfferID]
	if !ok || o.used || pi.fingerprint != o.candidateFP {
		return api.NotFound("offer not found")
	}
	o.used = true
	o.err = fmt.Errorf("%s declined the invitation", o.candidate)
	close(o.done)
	return nil
}

// loadCA reads the replicated CA key pair.
func (n *Node) loadCA() (*clusterCA, error) {
	f := n.currentFSM()
	c, err1 := f.get(store.KeyCACert)
	k, err2 := f.get(store.KeyCAKey)
	if err1 != nil || err2 != nil {
		return nil, api.Unavailable("cluster CA is not in the store")
	}
	return loadCA(c.Value, k.Value)
}

// handleRenew is POST /peer/v1/renew from a member: re-issue its certificate.
func (n *Node) handleRenew(pi peerInfo, csrPEM string) (string, error) {
	if !n.isLeader() {
		return "", noQuorum("not the leader")
	}
	d, ok := n.memberByID(pi.memberID)
	if !ok {
		return "", api.Forbidden("not a member")
	}
	ca, err := n.loadCA()
	if err != nil {
		return "", err
	}
	var ips []net.IP
	if ip := net.ParseIP(d.TailscaleIP); ip != nil {
		ips = append(ips, ip)
	}
	certPEM, err := ca.sign([]byte(csrPEM), d.ID, ips, []string{d.Name, d.TailscaleDNS})
	if err != nil {
		return "", api.BadRequest("csr: %v", err)
	}
	return string(certPEM), nil
}

// renewCertIfNeeded asks the leader for a new certificate near expiry.
func (n *Node) renewCertIfNeeded(ctx context.Context) {
	m := n.pki.material()
	if m == nil || time.Until(m.leaf.NotAfter) > certRenewBefore {
		return
	}
	addr := n.leaderAddr()
	if addr == "" {
		return
	}
	csr, err := n.pki.newCSR(csrInfo{NodeID: n.id.ID, Name: n.id.Name, IPs: n.certIPs(), DNS: n.certDNS()})
	if err != nil {
		return
	}
	var reply struct {
		NodeCert string `json:"node_cert"`
	}
	if n.isLeader() {
		pem, err := n.handleRenew(peerInfo{memberID: n.id.ID}, string(csr))
		if err != nil {
			n.log.Warn("certificate renewal", "err", err)
			return
		}
		reply.NodeCert = pem
	} else if err := n.peerJSON(ctx, n.memberHTTP, http.MethodPost, addr, "/peer/v1/renew", map[string]string{"csr": string(csr)}, &reply); err != nil {
		n.log.Warn("certificate renewal", "err", err)
		return
	}
	if err := n.pki.install([]byte(reply.NodeCert), m.caPEM); err != nil {
		n.log.Warn("certificate renewal install", "err", err)
		return
	}
	n.log.Info("node certificate renewed")
}

// ---------------------------------------------------------------- candidate side

// handleJoinOffer is POST /peer/v1/join-offer on the candidate.
func (n *Node) handleJoinOffer(ctx context.Context, r *http.Request, pi peerInfo, o joinOffer) (joinOfferReply, error) {
	ca, err := parseCertPEM([]byte(o.CACert))
	if err != nil {
		return joinOfferReply{}, api.BadRequest("offer ca_cert: %v", err)
	}
	if pi.leaf == nil {
		return joinOfferReply{}, api.Unauthorized("join offers need a member certificate")
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	if _, err := pi.leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return joinOfferReply{}, api.Unauthorized("offer sender is not a member of the offered cluster")
	}
	if pi.fingerprint != o.LeaderFingerprint {
		return joinOfferReply{}, api.Unauthorized("offer leader_fingerprint does not match the connection")
	}
	w, ok := n.tagged(ctx, r.RemoteAddr)
	if !ok {
		return joinOfferReply{}, api.Forbidden("offer sender is not a tagged tailnet peer")
	}
	if o.OfferID == "" || o.JoinSecret == "" || o.LeaderAddr == "" || o.ClusterID == "" {
		return joinOfferReply{}, api.BadRequest("incomplete offer")
	}
	if n.info().ClusterID == o.ClusterID {
		return joinOfferReply{}, api.Conflict("already a member of cluster %s", o.ClusterID)
	}
	if len(n.memberDocs()) > 1 {
		return joinOfferReply{State: "declined"}, nil
	}
	fromIP, _, _ := net.SplitHostPort(r.RemoteAddr)
	inv := &invitation{
		Invitation: api.Invitation{
			ID: o.OfferID, ClusterID: o.ClusterID, ClusterName: o.ClusterName, FromNode: whoisName(w), FromIP: fromIP,
			Fingerprint: o.LeaderFingerprint, ReceivedAt: n.nowUTC(), ExpiresAt: o.ExpiresAt,
		},
		offer: o, ca: ca,
	}
	if inv.FromNode == "" {
		inv.FromNode = fromIP
	}
	accept := false
	switch policy := n.cfg.Cluster.Join.AcceptInvitations; {
	case policy == "always":
		accept = true
	case policy == "fresh":
		accept = n.isFresh()
	case policy == "never":
	case strings.HasPrefix(policy, "cluster:"):
		for _, id := range strings.Split(strings.TrimPrefix(policy, "cluster:"), ",") {
			if strings.TrimSpace(id) == o.ClusterID {
				accept = true
			}
		}
		if !accept {
			return joinOfferReply{State: "declined"}, nil
		}
	}
	n.joins.mu.Lock()
	n.joins.invitations[inv.ID] = inv
	n.joins.mu.Unlock()
	if !accept {
		n.publish("cluster.invitation", inv.ID, inv.Invitation)
		return joinOfferReply{State: "await_consent"}, nil
	}
	if _, err := n.startJoinTask(ctx, inv, "root@pam"); err != nil {
		n.joins.mu.Lock()
		delete(n.joins.invitations, inv.ID)
		n.joins.mu.Unlock()
		return joinOfferReply{}, err
	}
	return joinOfferReply{State: "accepted"}, nil
}

// Invitations lists offers waiting for local consent.
func (n *Node) Invitations(_ context.Context) ([]api.Invitation, error) {
	n.joins.mu.Lock()
	defer n.joins.mu.Unlock()
	out := []api.Invitation{}
	now := time.Now()
	for id, inv := range n.joins.invitations {
		if now.After(inv.ExpiresAt) {
			delete(n.joins.invitations, id)
			continue
		}
		out = append(out, inv.Invitation)
	}
	return out, nil
}

// RespondInvitation accepts (join task) or declines an invitation.
func (n *Node) RespondInvitation(ctx context.Context, id string, accept bool) error {
	_, err := n.RespondInvitationTask(ctx, id, accept, "root@pam")
	return err
}

// RespondInvitationTask is RespondInvitation returning the join task UPID.
func (n *Node) RespondInvitationTask(ctx context.Context, id string, accept bool, user string) (api.UPID, error) {
	n.joins.mu.Lock()
	inv, ok := n.joins.invitations[id]
	n.joins.mu.Unlock()
	if !ok || time.Now().After(inv.ExpiresAt) {
		return "", api.NotFound("invitation %s not found", id)
	}
	if !accept {
		n.joins.mu.Lock()
		delete(n.joins.invitations, id)
		n.joins.mu.Unlock()
		hc := n.tr.pinnedClient(inv.Fingerprint, inv.ca, 10*time.Second)
		if err := n.peerJSON(ctx, hc, http.MethodPost, inv.offer.LeaderAddr, "/peer/v1/join-decline", joinDecline{OfferID: id}, nil); err != nil {
			n.log.Debug("join decline", "err", err)
		}
		return "", nil
	}
	return n.startJoinTask(ctx, inv, user)
}

func (n *Node) startJoinTask(ctx context.Context, inv *invitation, user string) (api.UPID, error) {
	if n.tasks == nil {
		return "", api.Unavailable("cluster module not initialised")
	}
	return n.tasks.Start(ctx, tasks.Spec{Type: "clusterjoin", ID: inv.ClusterName, User: user}, func(tctx context.Context, log tasks.Logger) error {
		err := n.performJoin(tctx, log, inv)
		n.joins.mu.Lock()
		delete(n.joins.invitations, inv.ID)
		n.joins.mu.Unlock()
		return err
	})
}

// performJoin completes the handshake from the candidate side and switches
// this node over to the new cluster.
func (n *Node) performJoin(ctx context.Context, log tasks.Logger, inv *invitation) error {
	n.joinMu.Lock()
	defer n.joinMu.Unlock()
	if n.info().ClusterID == inv.ClusterID {
		return nil
	}
	log.Printf("joining cluster %s (%s) via %s", inv.ClusterName, inv.ClusterID, inv.offer.LeaderAddr)
	csr, err := n.pki.newCSR(csrInfo{NodeID: n.id.ID, Name: n.id.Name, IPs: n.certIPs(), DNS: n.certDNS()})
	if err != nil {
		return err
	}
	var guests []api.GuestIndexEntry
	for _, g := range n.guestIndex() {
		g.Node = n.id.Name
		guests = append(guests, g)
	}
	req := joinRequest{
		OfferID: inv.ID, JoinSecret: inv.offer.JoinSecret, CSR: string(csr),
		Node:   api.Node{Name: n.id.Name, ID: n.id.ID, Version: n.opts.Version, TailscaleIP: n.ip.String(), TailscaleDNS: n.dns},
		Guests: guests,
	}
	hc := n.tr.pinnedClient(inv.Fingerprint, inv.ca, 30*time.Second)
	var resp joinResponse
	if err := n.peerJSON(ctx, hc, http.MethodPost, inv.offer.LeaderAddr, "/peer/v1/join", req, &resp); err != nil {
		return fmt.Errorf("join request: %w", err)
	}
	log.Printf("certificate issued; switching raft to the new cluster")
	return n.adoptCluster(ctx, log, resp)
}

// nodeScopedDocs selects the documents this node re-imports after joining
// (guests on this node, its networks, its node firewall, storages
// restricted to it).
func (n *Node) nodeScopedDocs(all []store.Entry) []store.Entry {
	own := map[int]bool{}
	for _, g := range n.guestIndex() {
		own[int(g.VMID)] = true
	}
	var out []store.Entry
	for _, e := range all {
		k := e.Key
		switch {
		case strings.HasPrefix(k, store.PrefixGuests):
			parts := strings.Split(strings.TrimPrefix(k, store.PrefixGuests), "/")
			if len(parts) >= 2 {
				var vmid int
				if _, err := fmt.Sscanf(parts[1], "%d", &vmid); err == nil && own[vmid] {
					out = append(out, e)
				}
			}
		case strings.HasPrefix(k, store.PrefixNetwork+n.id.Name+"/"):
			out = append(out, e)
		case k == store.KeyFirewallNode(n.id.Name):
			out = append(out, e)
		case strings.HasPrefix(k, store.PrefixStorage):
			var s struct {
				Nodes []string `json:"nodes"`
			}
			if json.Unmarshal(e.Value, &s) == nil && len(s.Nodes) == 1 && s.Nodes[0] == n.id.Name {
				out = append(out, e)
			}
		}
	}
	return out
}

// adoptCluster installs the issued certificate, replaces the local raft
// state with a fresh instance that follows the new cluster, and re-imports
// node-scoped documents.
func (n *Node) adoptCluster(ctx context.Context, log tasks.Logger, resp joinResponse) error {
	old := n.currentFSM().dump()
	reimport := n.nodeScopedDocs(old)

	n.closeRaft()
	backup := fmt.Sprintf("%s.pre-join-%s", n.raftDir, time.Now().UTC().Format("20060102T150405Z"))
	if err := os.Rename(n.raftDir, backup); err != nil {
		return fmt.Errorf("move old raft state: %w", err)
	}
	if err := n.pki.install([]byte(resp.NodeCert), []byte(resp.CACert)); err != nil {
		return fmt.Errorf("install certificate: %w", err)
	}
	if t, ok := n.memberHTTP.Transport.(*http.Transport); ok {
		t.CloseIdleConnections()
	}
	if err := n.openRaft(ctx, false); err != nil {
		return fmt.Errorf("restart raft: %w", err)
	}
	if err := n.waitLeader(ctx, 60*time.Second); err != nil {
		return fmt.Errorf("waiting for the cluster leader: %w", err)
	}
	if err := n.store.ReadBarrier(ctx); err != nil {
		return fmt.Errorf("catching up: %w", err)
	}
	log.Printf("joined cluster %s; re-importing %d node-scoped document(s)", resp.ClusterID, len(reimport))
	for _, e := range reimport {
		if _, err := n.store.Put(ctx, e.Key, e.Value, store.AnyRevision); err != nil {
			log.Printf("warning: re-import of %s failed: %v", e.Key, err)
		}
	}
	n.reconcileSelf(ctx)
	n.publish("cluster.member", n.id.Name, map[string]any{"node": n.id.Name, "id": n.id.ID, "action": "joined", "cluster_id": resp.ClusterID})
	log.Printf("node %s is now a member of cluster %s", n.id.Name, resp.ClusterID)
	return nil
}
